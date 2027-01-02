package transition

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// What holds for a member at every tick, and what delayed writes before a
// sentence that says it did not hold (delayed.put, order.runDelayed).
const (
	oneWriter   = "at every tick at most one writer: "
	newestToken = "a promotion carries the newest token the record holds: "
	aWriter     = "from every state some sequence of ticks reaches a writer: "
)

// returnsAt ends o at tick at: every region answers and applies the newest files
// from then on, and the Primary stays as it is.
func (o order) returnsAt(at int) order {
	n := slices.IndexFunc(o.evs, func(e event) bool { return e.at > at })
	if n < 0 {
		n = len(o.evs)
	}
	o.evs = slices.Clone(o.evs[:n])
	down, late := map[string]bool{}, map[string]bool{}
	for _, e := range o.evs {
		switch e.kind {
		case "down", "up":
			down[e.region] = e.kind == "down"
		case "late", "ontime":
			late[e.region] = e.kind == "late"
		}
	}
	for _, r := range o.regions {
		if down[r] {
			o.evs = append(o.evs, event{at, "up", r})
		}
		if late[r] {
			o.evs = append(o.evs, event{at, "ontime", r})
		}
	}
	return o
}

// breaking are orders made to break the move, each by what it does.
func breaking() map[string][]order {
	ab, abc := []string{"a", "b"}, []string{"a", "b", "c"}
	out := map[string][]order{}
	add := func(name string, regions []string, evs ...event) {
		n := len(out[name])
		out[name] = append(out[name], order{regions: regions, moved: n%3 == 1, three: n%5 == 2, reboot: n%7 == 3, evs: evs})
	}
	for i := range 14 {
		// a is lost at tick 2; its files name b from tick 15 on, and b is promoted
		// member by member after that. a answers again at each tick of it, for good
		// or for a moment.
		name := "a region answers again between the demotion and the promotion"
		for _, regions := range [][]string{ab, abc} {
			add(name, regions, event{2, "down", "a"}, event{13 + i, "up", "a"})
			add(name, regions, event{2, "down", "a"}, event{13 + i, "up", "a"}, event{14 + i + i%4, "down", "a"}, event{40, "up", "a"})
			add(name, regions, event{1, "desire", "b"}, event{2 + i%3, "down", "a"}, event{14 + i, "up", "a"}, event{24 + i, "desire", "a"})
		}
		name = "the file goes b, a, b within the delay of Flux"
		for gap := 1; gap <= 3; gap++ {
			add(name, ab, event{1, "desire", "b"}, event{3 + i, "desire", "a"}, event{3 + i + gap, "desire", "b"})
			add(name, ab, event{1, "desire", "b"}, event{2, "late", "a"}, event{3 + i, "desire", "a"}, event{3 + i + gap, "desire", "b"}, event{8 + i + gap, "ontime", "a"})
			add(name, ab, event{1, "desire", "b"}, event{3 + i, "desire", "a"}, event{4 + i, "down", "a"}, event{3 + i + gap, "desire", "b"}, event{7 + i + gap, "up", "a"})
		}
		name = "a move is called back twice"
		for gap := 1; gap <= 7; gap += 2 {
			add(name, ab, event{1, "desire", "b"}, event{2 + i, "desire", "a"}, event{2 + i + gap, "desire", "b"}, event{2 + i + 2*gap, "desire", "a"})
			add(name, ab, event{2, "down", "a"}, event{14 + i, "up", "a"}, event{14 + i + gap, "desire", "b"}, event{14 + i + 2*gap, "desire", "a"}, event{14 + i + 3*gap, "desire", "b"})
		}
		name = "a third region is named while the first still runs a primary"
		for _, long := range []int{3, 9, 30} {
			add(name, abc, event{1, "late", "a"}, event{2, "desire", "b"}, event{3 + i, "desire", "c"}, event{3 + i + long, "ontime", "a"})
			add(name, abc, event{2, "desire", "b"}, event{3 + i, "down", "b"}, event{4 + i, "desire", "c"}, event{4 + i + long, "up", "b"})
			add(name, abc, event{2, "down", "a"}, event{12 + i, "up", "a"}, event{12 + i, "late", "a"}, event{13 + i, "desire", "c"}, event{13 + i + long, "ontime", "a"})
		}
	}
	return out
}

// At every tick: at most one writer; a promotion carries the newest token the
// record holds; from every state some sequence of ticks reaches a writer. Each
// order is cut off at every tick of a part of them as well: that is the state from
// which a writer is to be reached.
func TestInvariant(t *testing.T) {
	for name, all := range breaking() {
		for _, d := range everyDelay {
			if d.name != "none" && d.name != "flux" && d.name != "all" && !d.fenced {
				continue
			}
			t.Run(name+"/"+d.name, func(t *testing.T) {
				t.Parallel()
				wrong, first := map[string]int{}, map[string]string{}
				play := func(o order, seed int64) {
					said := map[string]bool{}
					bad := o.runDelayed(t, d, seed)
					for _, b := range bad {
						kind := "anything else: "
						for _, k := range []string{oneWriter, newestToken, aWriter} {
							if strings.HasPrefix(b, k) {
								kind = k
							}
						}
						if kind != "anything else: " || len(said) == 0 {
							said[kind] = true
						}
					}
					for k := range said {
						if wrong[k]++; first[k] == "" {
							first[k] = fmt.Sprintf("seed %d: %s\n%s", seed, o, strings.Join(bad, "\n"))
						}
					}
				}
				for i, o := range all {
					if !long && i%4 != 0 {
						continue
					}
					play(o, int64(i))
					for at := o.evs[0].at; at < o.evs[len(o.evs)-1].at+4; at++ {
						if long || at%7 == i%7 {
							play(o.returnsAt(at), int64(i+at))
						}
					}
				}
				for k, n := range wrong {
					t.Errorf("%s%d orders fail; %s", k, n, first[k])
				}
			})
		}
	}
}

// Two databases, one move. After the tokens of both were read, one database of
// the old region was promoted and demoted once more by a file that arrived late:
// its token on the record is outdated and that of the other one is not. Each new
// primary gets its own newest one, also where the older one stands in its file.
func TestInvariant_AnOlderTokenOnOnlyOneOfTwoDatabases(t *testing.T) {
	for _, member := range []string{"wp", "db"} {
		for _, named := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, its new primary is named already %t", member, named), func(t *testing.T) {
				w, g := groupOf(t, true, "a", "a", "b")
				k, s := "acme/"+member, &gapRun{}
				w.setDesired("b")
				promotions := 0
				for range 60 {
					res := Plan(g, s.rec, w.view(), policy)
					s.rec = res.Record
					if len(s.rec.Tokens) == 2 && !named {
						break // the commit with them does not reach Git
					}
					if c := res.Commit; c != nil {
						w.commit(*c)
						if named && c.Member == k && c.Region == "b" {
							break
						}
					}
					w.apply()
					w.now = w.now.Add(10 * time.Second)
				}
				if got := w.files[k]["b"].Fields.Primary == "b"; got != named || len(s.rec.Tokens) != 2 {
					t.Fatalf("setup: named %t, tokens %v", got, s.rec.Tokens)
				}
				older := maps.Clone(s.rec.Tokens)
				w.demotions++
				newer := fmt.Sprintf("tok-a-%d", w.demotions)
				w.live[k]["a"].DB.DemotionToken, w.live[k]["a"].DB.LastPromotionToken, w.newest[k] = newer, "", newer
				s.ticks(w, g, policy, 40)
				for _, m := range g.Members {
					want := older[m.Key()]
					if m.Key() == k {
						want = newer
					}
					if db := w.live[m.Key()]["b"].DB; db.RunningPrimary != True || db.LastPromotionToken != want {
						t.Errorf("%s in b runs %s with %q, want the token %q; %s", m.App, db.RunningPrimary, db.LastPromotionToken, want, commitsString(w.commits))
					}
				}
				for _, c := range w.commits {
					if c.Region == c.Fields.Primary {
						promotions++
					}
				}
				if want := map[bool]int{false: 2, true: 3}[named]; promotions != want {
					t.Errorf("%d commits name b the primary in its own file, want %d: %s", promotions, want, commitsString(w.commits))
				}
			})
		}
	}
}

// The move a to b has named b the primary of wp with the token of a, and b is
// lost before it shows that it promoted. With a writer lease a person may send
// the group back to a. That move keeps what b was given: should b answer again
// before a is promoted, it is seen that it never used the token.
func TestRight_AMoveOnTheRightAloneKeepsWhatWasOwed(t *testing.T) {
	w, g := groupOf(t, false, "a", "a", "b")
	s, p := &gapRun{}, policy
	p.Fenced = true
	w.setDesired("b")
	for i := 0; i < 60 && w.files["acme/wp"]["b"].Fields.Primary != "b"; i++ {
		w.apply()
		s.rec = Plan(g, s.rec, w.view(), p).Record
		if c := Plan(g, s.rec, w.view(), p).Commit; c != nil {
			w.commit(*c)
		}
		w.now = w.now.Add(10 * time.Second)
	}
	given := w.files["acme/wp"]["b"].Fields.PromotionToken
	if given == "" {
		t.Fatalf("setup: %s", commitsString(w.commits))
	}
	w.down["b"] = w.now.Add(-time.Hour)
	w.setDesired("a")
	res := Plan(g, s.rec, w.view(), p)
	if r := res.Record; !r.LossMode || r.From != "b" || r.To != "a" {
		t.Fatalf("the move: %+v, %s", r, res.Message)
	}
	if o := res.Record.LastWriters["acme/wp"]; o.Region != "b" && res.Record.HandOver["acme/wp"] != given {
		t.Errorf("the move does not know of the token that b was given: %+v, %v", o, res.Record.HandOver)
	}
}
