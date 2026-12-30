package main

// ownci turn: which machine takes the next waiting light workflow, across the machines.
//
// Until now a light workflow was given to the machine with the lowest load at one moment
// (pick-light.sh) and then waited in that machine's queue however long it took. The load is an
// average of one minute, so the ten workflows a round handed out in one second all went to one
// machine: on 30 December a round waited more than 13 minutes with 14 of its 16 checks queued while
// one machine stood at load 55 on 16 cores and another was 82 % idle.
//
// The pattern is a work queue with one owner per workflow and a lease. The queue lives on ONE machine, the
// home machine (the first of /etc/ownci/machines), like the claims (claim.go) and the ledger; its
// state is one file, changed only under one lock. Each question comes from the one process that
// owns the workflow from its waiting to its end (light-run.sh on the machine of the round), and
// only that process acts on the answer:
//
//	go <machine> <number>  start it there. The number only ever grows; it stands for the place alone.
//	wait                   not now: ask again
//	none                   no machine is left for this workflow: it goes its round's own way
//	off                    this machine takes no part: every workflow of it goes its round's own way
//	away                   no machine tells its room: the same
//
// So a workflow is never given to two owners, and an answer that got lost on its way costs a place
// for turnLease at most, never a second start. Results are safe by the owner, which fetches them only from
// the machine it chose last; the number says nothing about them.
//
// The order is the one of queue.sh: the priority file of the home machine, then the ticket's own
// priority, then the pull request. Only the first of each of a machine's lines asks (light-run.sh:
// ordinary workflows, heavy ones, and each again for those that some machine could not run), so the
// state is small and the first of these is the first of all.
//
// A machine's room is its own answer (pick-light.sh -probe: the very rule by which its queue admits,
// queue.sh), asked of all at once and kept for turnRoomKept. What was given to a machine and has
// not arrived there yet is counted against it: the machine names the numbers that have arrived. Its
// queue keeps the last word: a workflow it does not admit in time comes back (exit 77) and asks again.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	turnGo   = "go"
	turnWait = "wait"
	turnNone = "none"
	turnOff  = "off"
	turnAway = "away"
)

const (
	// turnHeard: a waiting workflow that has not asked for so long has no owner any more (it asks
	// about once a second, and one question over ssh ends after turnAskLimit).
	turnHeard = 20 * time.Second
	// turnLease: a number that did not arrive at its machine by then holds no place there.
	turnLease = 120 * time.Second
	// turnRoomKept: the machines are asked for their room at most this often.
	turnRoomKept = 4 * time.Second
	// turnSilent: a machine that did not answer is not asked again for so long: each question
	// to it costs the whole turnProbeLimit.
	turnSilent     = 30 * time.Second
	turnProbeLimit = 5 * time.Second
	turnAskLimit   = 15 * time.Second
	// turnOnWay: so many may be on their way to one machine: its queue starts one each
	// OWNCI_LIGHT_GAP (10) seconds, and the way there takes a few.
	turnOnWay = 2
	// turnMixed: while machines of the list take no part, their rounds put workflows straight into
	// the queues of all; a workflow that waited so long then goes that way too.
	turnMixed = 5 * time.Minute
)

// turnWaiting is the first waiting workflow of a machine's line, as it asked last.
type turnWaiting struct {
	Ticket  string   // <priority>_<pull request>_<pid>_<workflow>, as in queue.sh
	Machine string   // where its round runs
	Heavy   bool     // a workflow of heavy-workflows.txt
	Not     []string // machines its owner could not start it on
	Heard   int64    // Unix milliseconds
}

func (w turnWaiting) same(o turnWaiting) bool { return w.Ticket == o.Ticket && w.Machine == o.Machine }

// inFront: both are the first of one and the same line, so the later one has followed the other.
func (w turnWaiting) inFront(o turnWaiting) bool {
	return w.Machine == o.Machine && w.Heavy == o.Heavy && (len(w.Not) > 0) == (len(o.Not) > 0)
}

// turnGiven is an answer "go" whose workflow was not seen at its machine yet.
type turnGiven struct {
	Number  int64
	Ticket  string
	From    string // the machine of the round
	Machine string // the machine it goes to
	Heavy   bool
	At      int64
}

// turnRoom is what a machine says of itself (pick-light.sh -probe).
type turnRoom struct {
	Places  int  // light workflows it would admit now
	Heavy   bool // a heavy workflow runs or waits there
	Running int
	Waiting int     // light workflows in its own queue
	Load    int     // the 1-minute load per core, times 100
	Seen    []int64 // the numbers that arrived there
}

type turnState struct {
	Last    int64 // the last number given
	Waiting []turnWaiting
	Given   []turnGiven
	Rooms   map[string]turnRoom
	Asked   int64            // when the machines were asked for their room
	Silent  map[string]int64 // when a machine did not answer
}

// parseRoom reads "room <places> <heavy> <running> <waiting> <load> <numbers|->". Any other answer
// is none: an older release of the runner prints a machine's name there, a machine that takes no
// workflow prints nothing.
func parseRoom(s string) (turnRoom, bool) {
	f := strings.Fields(s)
	if len(f) != 7 || f[0] != "room" {
		return turnRoom{}, false
	}
	var n []int
	for _, x := range f[1:6] {
		v, err := strconv.Atoi(x)
		if err != nil || v < 0 {
			return turnRoom{}, false
		}
		n = append(n, v)
	}
	r := turnRoom{Places: n[0], Heavy: n[1] != 0, Running: n[2], Waiting: n[3], Load: n[4]}
	if f[6] != "-" {
		for _, x := range strings.Split(f[6], ",") {
			if v, err := strconv.ParseInt(x, 10, 64); err == nil {
				r.Seen = append(r.Seen, v)
			}
		}
	}
	return r, true
}

// turnOrder is the place of a ticket among all: the smaller goes first (queue.sh, first_ticket).
func turnOrder(ticket string, priority []string) string {
	f := strings.SplitN(ticket, "_", 3)
	key := f[0]
	if len(f) > 1 {
		if pr := strings.TrimLeft(f[1], "0"); pr != "" {
			if i := slices.Index(priority, pr); i >= 0 {
				key = fmt.Sprintf("0.0%04d", i+1)
			}
		}
	}
	return key + "\t" + ticket
}

// digitsOf reads the priority file: the number of a pull request on each line, the first counts.
func digitsOf(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		n := strings.Map(func(r rune) rune {
			if r < '0' || r > '9' {
				return -1
			}
			return r
		}, l)
		if n = strings.TrimLeft(n, "0"); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// heard writes down that a workflow waits, and drops what is over: the workflows whose owners have
// not asked for turnHeard, the numbers older than turnLease, and any number given to this very
// workflow before: its owner is back, so nothing of it is on its way.
func (st *turnState) heard(now int64, w turnWaiting) {
	w.Heard = now
	st.Waiting = slices.DeleteFunc(st.Waiting, func(o turnWaiting) bool {
		return o.same(w) || o.inFront(w) || now-o.Heard > turnHeard.Milliseconds()
	})
	st.Waiting = append(st.Waiting, w)
	st.Given = slices.DeleteFunc(st.Given, func(g turnGiven) bool {
		return (g.Ticket == w.Ticket && g.From == w.Machine) || now-g.At > turnLease.Milliseconds()
	})
}

// told takes the machines' answers: a machine that gave none has no room, and is left alone.
func (st *turnState) told(now int64, asked []string, rooms map[string]turnRoom) {
	st.Asked, st.Rooms = now, rooms
	if st.Silent == nil {
		st.Silent = map[string]int64{}
	}
	for _, m := range asked {
		if _, ok := rooms[m]; ok {
			delete(st.Silent, m)
		} else {
			st.Silent[m] = now
		}
	}
	st.Given = slices.DeleteFunc(st.Given, func(g turnGiven) bool { return slices.Contains(rooms[g.Machine].Seen, g.Number) })
}

// onWay is how many workflows were given to the machine and have not arrived there, and whether
// one of them is heavy.
func (st *turnState) onWay(machine string) (n int, heavy bool) {
	for _, g := range st.Given {
		if g.Machine == machine {
			n++
			heavy = heavy || g.Heavy
		}
	}
	return n, heavy
}

// choose is the machine where w starts now: "" none. pass: those behind w may go first all the
// same, because what holds w does not hold them: a heavy workflow while every machine has a heavy
// one, or a workflow that may not go to the only machine with room.
func (st *turnState) choose(w turnWaiting, members []string) (machine string, pass bool) {
	type place struct {
		name string
		key  [4]int
	}
	var best *place
	open := false
	for _, m := range members {
		r, ok := st.Rooms[m]
		if !ok {
			continue
		}
		way, heavy := st.onWay(m)
		if heavy || (w.Heavy && r.Heavy) {
			continue
		}
		own := 1
		if m == w.Machine {
			own = 0 // no copy of the run folder
		}
		p := place{m, [4]int{way, r.Load / 10, own, r.Load}}
		if w.Heavy {
			// It waits there until few enough run (queue.sh), and nothing else is sent meanwhile.
			p.key = [4]int{r.Running + r.Waiting + way, r.Load / 10, own, r.Load}
		} else if r.Waiting > 0 || way >= turnOnWay || r.Places <= way {
			continue
		}
		open = true
		if slices.Contains(w.Not, m) {
			continue
		}
		if best == nil || slices.Compare(p.key[:], best.key[:]) < 0 {
			best = &p
		}
	}
	if best != nil {
		return best.name, false
	}
	return "", w.Heavy || open
}

// decide answers w: the first waiting workflow that a machine has room for goes, nobody before it.
func (st *turnState) decide(now int64, w turnWaiting, members, priority []string) string {
	left := false
	for _, m := range members {
		if _, ok := st.Rooms[m]; ok && !slices.Contains(w.Not, m) {
			left = true
		}
	}
	if !left {
		if len(st.Rooms) == 0 {
			return turnAway
		}
		return turnNone
	}
	line := slices.Clone(st.Waiting)
	slices.SortStableFunc(line, func(a, b turnWaiting) int {
		return strings.Compare(turnOrder(a.Ticket, priority), turnOrder(b.Ticket, priority))
	})
	for _, h := range line {
		m, pass := st.choose(h, members)
		if m == "" {
			if pass {
				continue
			}
			return turnWait
		}
		if !h.same(w) {
			return turnWait
		}
		st.Last = max(st.Last+1, now)
		st.Given = append(st.Given, turnGiven{Number: st.Last, Ticket: w.Ticket, From: w.Machine, Machine: m, Heavy: w.Heavy, At: now})
		st.Waiting = slices.DeleteFunc(st.Waiting, w.same)
		return fmt.Sprintf("%s %s %d", turnGo, m, st.Last)
	}
	return turnWait
}

// turnQueue is the queue on the home machine.
type turnQueue struct {
	dir      string // of its state and its locks
	machines []string
	// members reads which machines take part, priority the pull requests that go first.
	members, priority func() []string
	// rooms asks machines for their room, all at once.
	rooms func(names []string) map[string]turnRoom
	now   func() time.Time
}

// change runs f on the state under its lock and writes the state back, by one rename.
func (q *turnQueue) change(f func(st *turnState)) error {
	unlock, err := lockHead(q.dir, "state")
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(q.dir, "state.json")
	var st turnState
	b, err := os.ReadFile(path) // #nosec G304 -- the queue's own state file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &st); err != nil {
			// The numbers go on: the next one is at least the time (decide).
			fmt.Fprintln(os.Stderr, "ownci turn: the state is not readable and begins anew:", err)
			st = turnState{}
		}
	}
	f(&st)
	if b, err = json.Marshal(st); err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// turn answers the workflow w, which has waited so long.
func (q *turnQueue) turn(w turnWaiting, waited time.Duration) (string, error) {
	var members []string
	for _, m := range q.members() {
		if m == "all" {
			members = slices.Clone(q.machines)
			break
		}
		if slices.Contains(q.machines, m) {
			members = append(members, m)
		}
	}
	if !slices.Contains(members, w.Machine) {
		return turnOff, nil
	}
	if len(members) < len(q.machines) && waited >= turnMixed {
		return turnNone, nil
	}
	answer := ""
	var ask []string
	err := q.change(func(st *turnState) {
		now := q.now().UnixMilli()
		st.heard(now, w)
		if age := now - st.Asked; age >= 0 && age <= turnRoomKept.Milliseconds() {
			answer = st.decide(now, w, members, q.priority())
			return
		}
		for _, m := range members {
			if t, ok := st.Silent[m]; !ok || now-t > turnSilent.Milliseconds() {
				ask = append(ask, m)
			}
		}
	})
	if err != nil || answer != "" {
		return answer, err
	}
	// One question to the machines at a time, and the line stays open meanwhile.
	done, ok, err := tryLock(filepath.Join(q.dir, "rooms.lock"))
	if err != nil || !ok {
		return turnWait, err
	}
	defer done()
	rooms := q.rooms(ask)
	err = q.change(func(st *turnState) {
		now := q.now().UnixMilli()
		st.told(now, ask, rooms)
		st.heard(now, w)
		answer = st.decide(now, w, members, q.priority())
	})
	return answer, err
}

func tryLock(path string) (release func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- a lock of the queue's folder
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, true, nil
}

// roomsOver asks each machine, this one directly and another over ssh, for turnProbeLimit at most.
func roomsOver(me, src, key string, addrs map[string]string) func([]string) map[string]turnRoom {
	return func(names []string) map[string]turnRoom {
		out := map[string]turnRoom{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, m := range names {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), turnProbeLimit)
				defer cancel()
				probe := []string{"sh", src + "/pick-light.sh", "-probe"}
				if m != me {
					addr := addrs[m]
					if addr == "" || addr == "local" {
						return
					}
					probe = append(append(sshCommand(key), "root@"+addr), probe...)
				}
				cmd := exec.CommandContext(ctx, probe[0], probe[1:]...) // #nosec G204 -- the runner's own script, here or on a machine of the machines file
				cmd.WaitDelay = time.Second
				b, err := cmd.Output()
				if r, ok := parseRoom(string(b)); err == nil && ok {
					mu.Lock()
					out[m] = r
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		return out
	}
}

// turnWord: a ticket or a list of machines. The name of a workflow file comes from a pull request,
// and ssh hands the words to a shell.
var turnWord = regexp.MustCompile(`^[A-Za-z0-9._,-]*$`)

func runTurn(args []string) error {
	fl := flag.NewFlagSet("turn", flag.ContinueOnError)
	ticket := fl.String("ticket", "", "the waiting workflow, <priority>_<pull request>_<pid>_<workflow>")
	from := fl.String("from", machineName(), "the machine of its round")
	heavy := fl.Bool("heavy", false, "a workflow of heavy-workflows.txt")
	not := fl.String("not", "", "machines it could not be started on, comma-separated")
	waited := fl.Int("waited", 0, "seconds it has waited")
	here := fl.Bool("here", false, "this machine holds the queue (a question passed on to the home machine)")
	me := fl.String("me", machineName(), "name of this machine")
	ci := fl.String("ci", "/var/lib/ci", "the runner's state folder")
	src := fl.String("src", "/opt/ownci/src", "the runner's scripts, on every machine")
	machines := fl.String("machines", "/etc/ownci/machines", "the machines file (its first machine holds the queue)")
	key := fl.String("key", "/root/.ssh/ownci_workers", "the key that reaches the other machines")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *ticket == "" || !turnWord.MatchString(*ticket) || !turnWord.MatchString(*from) || !turnWord.MatchString(*not) {
		return fmt.Errorf("usage: ownci turn -ticket T [-from M] [-heavy] [-not M,...] [-waited S] (letters, digits, dot, line and underscore)")
	}
	b, err := os.ReadFile(*machines) // #nosec G304 -- the machines file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	list := string(b)
	home, addr := homeOf(list)
	if home == "" {
		fmt.Println(turnOff)
		return nil
	}
	if !*here && home != *me {
		if addr == "" || addr == "local" {
			return fmt.Errorf("no address of the home machine %s in %s", home, *machines)
		}
		ctx, cancel := context.WithTimeout(context.Background(), turnAskLimit)
		defer cancel()
		a := append(sshCommand(*key), "root@"+addr, "/usr/local/bin/ownci", "turn", "-here", "-ticket", *ticket, "-from", *from,
			"-heavy="+strconv.FormatBool(*heavy), "-waited", strconv.Itoa(*waited))
		if *not != "" {
			a = append(a, "-not", *not)
		}
		cmd := exec.CommandContext(ctx, a[0], a[1:]...) // #nosec G204 -- ssh to the home machine of the machines file, words checked above
		cmd.WaitDelay = time.Second
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("the queue on the home machine %s: %v", home, err)
		}
		answer, priority, _ := strings.Cut(out.String(), "\n")
		if err := keepPriority(filepath.Join(*ci, "queue"), priority); err != nil {
			fmt.Fprintln(os.Stderr, "ownci turn: the copy of the priority file:", err)
		}
		fmt.Println(answer)
		return nil
	}
	var names []string
	for _, l := range strings.Split(list, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			names = append(names, f[0])
		}
	}
	queue := filepath.Join(*ci, "queue")
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(queue, name)) // #nosec G304 -- a file of the queue folder; missing: empty
		return string(b)
	}
	q := &turnQueue{
		dir:      filepath.Join(queue, "turn"),
		machines: names,
		members: func() []string {
			var out []string
			for _, l := range strings.Split(read("any-machine"), "\n") {
				if f := strings.Fields(l); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
					out = append(out, f[0])
				}
			}
			return out
		},
		priority: func() []string { return digitsOf(read("priority")) },
		rooms:    roomsOver(home, *src, *key, addrsOf(list)),
		now:      time.Now,
	}
	w := turnWaiting{Ticket: *ticket, Machine: *from, Heavy: *heavy}
	for _, m := range strings.Split(*not, ",") {
		if m != "" {
			w.Not = append(w.Not, m)
		}
	}
	answer, err := q.turn(w, time.Duration(*waited)*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(answer)
	if *here {
		for _, pr := range q.priority() {
			fmt.Println(pr)
		}
	}
	return nil
}

// keepPriority keeps the priority list that came with an answer as any.priority of the asking
// machine, whose own lines read it (queue.sh, first_ticket): the file itself lies on the home machine,
// and a pull request that was put there after its round began must be first in every line.
func keepPriority(queue, list string) error {
	path := filepath.Join(queue, "any.priority")
	old, err := os.ReadFile(path) // #nosec G304 -- a file of the queue folder
	if err == nil && string(old) == list {
		return nil
	}
	tmp := fmt.Sprintf("%s.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, []byte(list), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
