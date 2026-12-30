package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fleet stands for the check machines of the queue: what each has room for and what arrived there.
type fleet struct {
	mu      sync.Mutex
	rooms   map[string]turnRoom
	members []string
	prio    []string
	clock   time.Time
	step    time.Duration // the clock moves by this at every look
	asked   [][]string    // the machines named in each question
}

func newFleet(rooms map[string]turnRoom) *fleet {
	return &fleet{rooms: rooms, members: []string{"all"}, clock: time.UnixMilli(1_800_000_000_000)}
}

// queue is the queue as one asking process opens it.
func (f *fleet) queue(dir string) *turnQueue {
	return &turnQueue{
		dir:      dir,
		machines: []string{"a", "b", "c"},
		members:  func() []string { return f.members },
		priority: func() []string { return f.prio },
		rooms: func(names []string) map[string]turnRoom {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.asked = append(f.asked, names)
			out := map[string]turnRoom{}
			for _, m := range names {
				if r, ok := f.rooms[m]; ok {
					r.Seen = slices.Clone(r.Seen)
					out[m] = r
				}
			}
			return out
		},
		now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.clock = f.clock.Add(f.step)
			return f.clock
		},
	}
}

func (f *fleet) later(d time.Duration) { f.mu.Lock(); f.clock = f.clock.Add(d); f.mu.Unlock() }

// ask is one question; a "go" is given without its number.
func ask(t *testing.T, q *turnQueue, w turnWaiting, waited time.Duration) string {
	t.Helper()
	got, err := q.turn(w, waited)
	if err != nil {
		t.Fatal(err)
	}
	if m, _, ok := strings.Cut(strings.TrimPrefix(got, "go "), " "); ok {
		return "go " + m
	}
	return got
}

func want(t *testing.T, what, got, right string) {
	t.Helper()
	if got != right {
		t.Errorf("%s: %q, not %q", what, got, right)
	}
}

func inLine(prio string, pr int, machine string) turnWaiting {
	return turnWaiting{Ticket: fmt.Sprintf("%s_%07d_77_w", prio, pr), Machine: machine}
}

// Two machines (here five askers of three) ask at the same moment for the one free place.
func TestOnePlaceGoesToOneOfThoseWhoAskAtOnce(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}, "c": {Places: 1}})
	dir := t.TempDir()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var given []string
	begin := make(chan struct{})
	for i := range 6 {
		wg.Go(func() {
			w := inLine("1.0", 100+i, []string{"a", "b", "c"}[i%3])
			q := f.queue(dir)
			<-begin
			// Each goes on asking for a while after the place was given.
			for more := 20; more > 0; {
				mu.Lock()
				if len(given) > 0 {
					more--
				}
				mu.Unlock()
				got, err := q.turn(w, 0)
				if err != nil {
					t.Error(err)
					return
				}
				if strings.HasPrefix(got, "go ") {
					mu.Lock()
					given = append(given, got)
					mu.Unlock()
					return
				}
			}
		})
	}
	close(begin)
	wg.Wait()
	if len(given) != 1 || !strings.HasPrefix(given[0], "go c ") {
		t.Fatalf("one free place, on c, was given as %q", given)
	}
}

// Three machines' lines empty at once into three machines with exactly enough places for all.
func TestEveryWorkflowIsPlacedOnceAndNoMachineGetsMoreThanItHasRoomFor(t *testing.T) {
	const places, each = 8, 8
	f := newFleet(map[string]turnRoom{"a": {Places: places}, "b": {Places: places}, "c": {Places: places}})
	f.step = 200 * time.Millisecond
	dir := t.TempDir()
	var wg sync.WaitGroup
	numbers := map[int64]string{}
	for i, from := range []string{"a", "b", "c"} {
		wg.Go(func() {
			q := f.queue(dir)
			for n := range each {
				w := inLine("1.0", 100*i+n, from)
				for try := 0; ; try++ {
					got, err := q.turn(w, 0)
					if err != nil || try > 20000 {
						t.Errorf("%s: %q %v", w.Ticket, got, err)
						return
					}
					x := strings.Fields(got)
					if x[0] != turnGo {
						continue
					}
					no, _ := strconv.ParseInt(x[2], 10, 64)
					// It arrives and starts there.
					f.mu.Lock()
					if other, ok := numbers[no]; ok {
						t.Errorf("number %d was given to %s and %s", no, other, w.Ticket)
					}
					numbers[no] = w.Ticket
					r := f.rooms[x[1]]
					r.Places--
					r.Running++
					r.Seen = append(slices.Clone(r.Seen), no)
					if r.Places < 0 {
						t.Errorf("%s got %d workflows and has %d places", x[1], r.Running, places)
					}
					f.rooms[x[1]] = r
					f.mu.Unlock()
					break
				}
			}
		})
	}
	wg.Wait()
	if len(numbers) != 3*each {
		t.Errorf("%d of %d workflows were placed", len(numbers), 3*each)
	}
}

func TestTheOrderHoldsAcrossMachines(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}, "c": {}})
	f.prio = []string{"12", "7"}
	q := f.queue(t.TempDir())
	old, fix, named, first := inLine("1.1000", 5, "a"), inLine("0.2000", 6, "b"), inLine("1.3000", 7, "c"), inLine("1.4000", 12, "a")
	for _, w := range []turnWaiting{old, fix, named} {
		want(t, "no room anywhere", ask(t, q, w, 0), turnWait)
	}
	f.rooms["b"] = turnRoom{Places: 1}
	f.later(turnRoomKept + time.Second)
	want(t, "the oldest, behind the priority file and a repair", ask(t, q, old, 0), turnWait)
	want(t, "the repair, behind the priority file", ask(t, q, fix, 0), turnWait)
	// A round of 12 begins on a: it is the first of a's line now.
	want(t, "the first of the priority file", ask(t, q, first, 0), "go b")
	want(t, "the place is taken", ask(t, q, named, 0), turnWait)
	f.rooms["b"] = turnRoom{Places: 3, Seen: []int64{f.clock.UnixMilli()}}
	f.later(turnRoomKept + time.Second)
	want(t, "the second of the priority file", ask(t, q, named, 0), "go b")
	want(t, "the oldest, behind the repair", ask(t, q, old, 0), turnWait)
	want(t, "the repair", ask(t, q, fix, 0), "go b")
}

func TestWhichMachineIsChosen(t *testing.T) {
	free := turnRoom{Places: 5, Load: 20}
	for _, c := range []struct {
		what  string
		rooms map[string]turnRoom
		w     turnWaiting
		right string
	}{
		{"all alike: its own", map[string]turnRoom{"a": free, "b": free, "c": free}, turnWaiting{Machine: "b"}, "go b"},
		{"a lower load", map[string]turnRoom{"a": free, "b": {Places: 5, Load: 90}, "c": {Places: 5, Load: 5}}, turnWaiting{Machine: "b"}, "go c"},
		{"one waits on its own", map[string]turnRoom{"a": {Places: 5, Waiting: 1}, "b": free}, turnWaiting{Machine: "a"}, "go b"},
		{"places nowhere", map[string]turnRoom{"a": {Waiting: 3}, "b": {}, "c": {}}, turnWaiting{Machine: "a"}, turnWait},
		{"only where it could not start", map[string]turnRoom{"a": {}, "b": free}, turnWaiting{Machine: "a", Not: []string{"b"}}, turnWait},
		{"it could start nowhere", map[string]turnRoom{"a": free, "b": free}, turnWaiting{Machine: "a", Not: []string{"b", "a"}}, turnNone},
		{"no machine answers", map[string]turnRoom{}, turnWaiting{Machine: "a"}, turnAway},
		{"heavy: the machine with the fewest, room or not", map[string]turnRoom{"a": {Running: 9}, "b": {Running: 7}, "c": {Places: 5, Running: 5, Heavy: true}},
			turnWaiting{Machine: "a", Heavy: true}, "go b"},
		{"heavy: one on each machine", map[string]turnRoom{"a": {Places: 5, Heavy: true}, "b": {Places: 5, Heavy: true}}, turnWaiting{Machine: "a", Heavy: true}, turnWait},
	} {
		c.w.Ticket = "1.0_0000001_77_w"
		want(t, c.what, ask(t, newFleet(c.rooms).queue(t.TempDir()), c.w, 0), c.right)
	}
}

func TestWhatHoldsOneWorkflowDoesNotHoldAnother(t *testing.T) {
	heavyEverywhere := map[string]turnRoom{"a": {Places: 2, Heavy: true}, "b": {Places: 2, Heavy: true}}
	q := newFleet(heavyEverywhere).queue(t.TempDir())
	h := inLine("0.1", 1, "a")
	h.Heavy = true
	want(t, "a second heavy one", ask(t, q, h, 0), turnWait)
	want(t, "an ordinary one behind it", ask(t, q, inLine("1.0", 2, "a"), 0), "go a")

	q = newFleet(map[string]turnRoom{"a": {}, "b": {Places: 2}}).queue(t.TempDir())
	e := inLine("0.1", 1, "a")
	e.Not = []string{"b"}
	want(t, "one that may not go to b", ask(t, q, e, 0), turnWait)
	want(t, "the next one goes to b", ask(t, q, inLine("1.0", 2, "a"), 0), "go b")
	want(t, "one that may not go to b, again", ask(t, q, e, 0), turnWait)

	// Both are the first of a line of their machine: the older one keeps its place in the common line.
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}, "c": {}})
	q = f.queue(t.TempDir())
	n := inLine("1.0", 2, "a")
	want(t, "one that may not go to b, no room", ask(t, q, e, 0), turnWait)
	want(t, "an ordinary one of the same machine", ask(t, q, n, 0), turnWait)
	f.rooms["c"] = turnRoom{Places: 1}
	f.later(turnRoomKept + time.Second)
	want(t, "the ordinary one, behind it", ask(t, q, n, 0), turnWait)
	want(t, "the one that may not go to b", ask(t, q, e, 0), "go c")

	// A heavy one on its way waits there until few enough run: nothing is sent after it.
	q = newFleet(map[string]turnRoom{"a": {Places: 2}}).queue(t.TempDir())
	want(t, "the heavy one", ask(t, q, h, 0), "go a")
	want(t, "an ordinary one after it", ask(t, q, inLine("1.0", 2, "a"), 0), turnWait)
}

func TestAtMostTwoAreOnTheirWayToAMachine(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {Places: 9}})
	q := f.queue(t.TempDir())
	want(t, "first", ask(t, q, inLine("1.0", 1, "a"), 0), "go a")
	want(t, "second", ask(t, q, inLine("1.0", 2, "a"), 0), "go a")
	want(t, "third", ask(t, q, inLine("1.0", 3, "a"), 0), turnWait)
	// An answer that never became a workflow there holds the place until its lease ends.
	f.later(turnLease - time.Second)
	want(t, "third, before the leases end", ask(t, q, inLine("1.0", 3, "a"), 0), turnWait)
	f.later(5 * time.Second)
	want(t, "third, after them", ask(t, q, inLine("1.0", 3, "a"), 0), "go a")
}

func TestAnAnswerThatWasLostIsVoidWhenItsOwnerAsksAgain(t *testing.T) {
	q := newFleet(map[string]turnRoom{"a": {Places: 1}}).queue(t.TempDir())
	w := inLine("1.0", 1, "b")
	one, err := q.turn(w, 0)
	if err != nil {
		t.Fatal(err)
	}
	two, err := q.turn(w, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(one, "go a ") || !strings.HasPrefix(two, "go a ") || one >= two {
		t.Errorf("the place was given as %q, then as %q", one, two)
	}
	want(t, "another one", ask(t, q, inLine("1.0", 2, "a"), 0), turnWait)
}

func TestAnOwnerThatIsGoneHoldsNobody(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}})
	q := f.queue(t.TempDir())
	want(t, "the first", ask(t, q, inLine("0.1", 1, "a"), 0), turnWait)
	f.rooms["b"] = turnRoom{Places: 1}
	f.later(turnRoomKept + time.Second)
	want(t, "the second behind it", ask(t, q, inLine("1.0", 2, "b"), 0), turnWait)
	f.later(turnHeard)
	want(t, "the first asks no more", ask(t, q, inLine("1.0", 2, "b"), 0), "go b")
}

func TestWhoTakesPart(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}, "c": {Places: 1}})
	q := f.queue(t.TempDir())
	f.members = nil
	want(t, "nobody is named", ask(t, q, inLine("1.0", 1, "a"), 0), turnOff)
	f.members = []string{"a", "b", "somebody"}
	want(t, "c takes no part and asks", ask(t, q, inLine("1.0", 1, "c"), 0), turnOff)
	want(t, "c takes no part and has room", ask(t, q, inLine("1.0", 1, "a"), 0), turnWait)
	want(t, "... and the queues of a and b stay full from c's rounds", ask(t, q, inLine("1.0", 1, "a"), turnMixed), turnNone)
	f.members = []string{"all"}
	f.later(turnRoomKept + time.Second)
	want(t, "all take part", ask(t, q, inLine("1.0", 1, "a"), turnMixed), "go c")
}

func TestAMachineThatDoesNotAnswerIsLeftAloneForAWhile(t *testing.T) {
	f := newFleet(map[string]turnRoom{"a": {}, "b": {}})
	q := f.queue(t.TempDir())
	w := inLine("1.0", 1, "a")
	ask(t, q, w, 0)
	f.later(turnRoomKept + time.Second)
	ask(t, q, w, 0)
	f.later(turnSilent)
	ask(t, q, w, 0)
	if got := fmt.Sprint(f.asked); got != "[[a b c] [a b] [a b c]]" {
		t.Errorf("the machines were asked for their room as %s", got)
	}
}

func TestAStateThatCannotBeReadBeginsAnewWithHigherNumbers(t *testing.T) {
	dir := t.TempDir()
	f := newFleet(map[string]turnRoom{"a": {Places: 5}})
	q := f.queue(dir)
	one, err := q.turn(inLine("1.0", 1, "a"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"Last": 18`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.later(time.Millisecond)
	two, err := q.turn(inLine("1.0", 2, "a"), 0)
	if err != nil || one >= two {
		t.Errorf("%q, then %q, %v", one, two, err)
	}
}

func TestOnlyAWholeAnswerIsARoom(t *testing.T) {
	r, ok := parseRoom("room 3 1 7 2 45 1800,1801\n")
	if !ok || r.Places != 3 || !r.Heavy || r.Running != 7 || r.Waiting != 2 || r.Load != 45 || !slices.Equal(r.Seen, []int64{1800, 1801}) {
		t.Errorf("read as %+v, %v", r, ok)
	}
	for _, s := range []string{"", "b", "room", "room 3 1 7 2 45", "room 3 1 7 2 x -", "room -1 0 0 0 0 -"} {
		if _, ok := parseRoom(s); ok {
			t.Errorf("%q is taken for a room", s)
		}
	}
}

func TestThePriorityListIsKeptWhereItWasAsked(t *testing.T) {
	dir := t.TempDir()
	for _, list := range []string{"12\n7\n", "7\n", ""} {
		if err := keepPriority(dir, list); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "any.priority")) // #nosec G304 -- a file of the test's own folder
		if err != nil || string(b) != list {
			t.Errorf("kept %q, not %q (%v)", b, list, err)
		}
	}
	if got := digitsOf("#12 \n\n7\n12\n"); !slices.Equal(got, []string{"12", "7"}) {
		t.Errorf("the priority file is read as %q", got)
	}
}

// The words of a question go through ssh to a shell, and a workflow's name comes from a pull request.
func TestAQuestionWithAnotherWordIsRefused(t *testing.T) {
	list := filepath.Join(t.TempDir(), "machines")
	if err := os.WriteFile(list, []byte("a 192.0.2.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-ticket", ""},
		{"-ticket", "1.0_0000001_77_w;reboot"},
		{"-ticket", "1.0_0000001_77_w", "-from", "$(x)"},
		{"-ticket", "1.0_0000001_77_w", "-not", "b c"},
	} {
		err := runTurn(append(args, "-machines", list, "-me", "b", "-key", list))
		if err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
			t.Errorf("%q: %v", args, err)
		}
	}
}
