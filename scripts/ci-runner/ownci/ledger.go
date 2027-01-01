package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The ledger of a commit holds, for each context and each workflow that has a job of that name,
// the newest result, the one of the workflow try that STARTED last, and beside it the newest try
// that still waits or runs. A commit status is one value that every run of the head overwrites, so
// without it the last writer won: a workflow run again by name ended green, and the head's whole
// run, still going, posted its own older error over it.
//
// The pattern: at-least-once posting onto a last-writer-wins register whose version is the start
// time of the try, not the time of the post. Every writer first records its part, then posts what
// the ledger says, then looks again and posts once more when the ledger has moved meanwhile. A
// post is therefore idempotent, and two writers at the same moment end on the same value.
//
// The start is the clock of the machine the try runs on, not a number the ledger gives out: the
// order in which tries reach the ledger is not the order in which they started (a machine that did
// not reach it reports at the end of its run), and a late report of an old try must stay old. Two
// tries of one workflow start minutes apart; the machines' clocks must agree better than that.
//
// A try that is killed while it waits would hold its context pending: ownci settle ends that wait
// (settle.go).
//
// It lies on the first machine of the machines file, as the claims do, because a head's runs may
// be on two machines; the others reach it over ssh. A ledger that does not answer never stops a
// status: the watcher then posts from what its own machine knows, as before there was a ledger.

// share is one workflow's part of a context: what one try of one workflow says of it.
type share struct {
	Context, Workflow string
	Start             int64 // when the try started (Unix milliseconds)
	State, Desc       string
}

// waited is the State of an entry that an exchange with the ledger returns beside the parts: a try
// that waited, and counted, until the exchange. Its line has no description, and a program that does
// not know it reads no line of fewer than five fields.
const waited = "waited"

func (e share) line() string {
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace
	if e.State == waited {
		return fmt.Sprintf("%s\t%s\t%d\t%s\n", clean(e.Context), clean(e.Workflow), e.Start, waited)
	}
	return fmt.Sprintf("%s\t%s\t%d\t%s\t%s\n", clean(e.Context), clean(e.Workflow), e.Start, clean(e.State), clean(e.Desc))
}

func readParts(text string) []share {
	var out []share
	for _, l := range strings.Split(text, "\n") {
		f := strings.SplitN(l, "\t", 5)
		if len(f) == 4 && f[3] == waited {
			f = append(f, "")
		}
		if len(f) < 5 {
			continue
		}
		start, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			continue
		}
		out = append(out, share{f[0], f[1], start, f[3], f[4]})
	}
	return out
}

// newer says whether next takes the place of old, an entry of the same kind (a result, or a try
// that waits): the one whose try started later counts, and a try may correct itself.
func newer(old, next share) bool { return next.Start >= old.Start }

// waits: the entry is no result, its try goes on.
func waits(e share) bool { return e.State == "pending" }

// tryMark precedes, at the end of a pending status's description, the start of the try that posted
// it: the version the ledger orders by, carried by the status itself. A run whose watcher did not
// reach the ledger is known at the commit only, and this says which of two tries is the newer
// without a comparison of a posting time with a machine's clock.
const tryMark = "; try "

func withTry(desc string, start int64) string { return desc + tryMark + strconv.FormatInt(start, 10) }

// tryOf is the start of the try a pending status is of; 0: it names none.
func tryOf(s commitStatus) int64 {
	if s.State != "pending" {
		return 0
	}
	return tryIn(s.Description)
}

// tryIn is the start of the try a description ends with; 0: it names none.
func tryIn(desc string) int64 {
	i := strings.LastIndex(desc, tryMark)
	if i < 0 {
		return 0
	}
	n, err := strconv.ParseInt(desc[i+len(tryMark):], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// waitsFor is desc, the description of a pending status, ending with the newest try it waits for; the
// part that reported last may have been a green one, which names none. 0: that is not known.
func waitsFor(desc string, try int64) string {
	if own := tryIn(desc); own > 0 {
		if try <= own {
			return desc
		}
		desc = desc[:strings.LastIndex(desc, tryMark)]
	}
	if try == 0 {
		return desc
	}
	return withTry(desc, try)
}

// partsOf is where the ledger has the result and the waiting try of one workflow's part of a
// context; -1: it has none.
func partsOf(all []share, context, workflow string) (result, waiting int) {
	result, waiting = -1, -1
	for i, e := range all {
		switch {
		case e.Context != context || e.Workflow != workflow:
		case waits(e):
			waiting = i
		default:
			result = i
		}
	}
	return result, waiting
}

// mergeParts puts next into the ledger's parts. The newest RESULT and the newest try that WAITS
// are two entries: a waiting try never erases a result, and a result gives way only to one whose
// try started at the same time or later. With one entry for both, a third try that only waited
// erased a newer red, and the older green that ended after it was then taken for the newest. A
// result ends the wait of its own try and of every earlier one. A result without a description
// (ownci restate knows the state only) keeps the one the ledger has of the same try and state.
func mergeParts(have, next []share) []share {
	out := append([]share{}, have...)
	for _, e := range next {
		r, w := partsOf(out, e.Context, e.Workflow)
		if waits(e) {
			switch {
			case r >= 0 && e.Start <= out[r].Start: // that try, or a later one, has ended
			case w < 0:
				out = append(out, e)
			case newer(out[w], e):
				out[w] = e
			}
			continue
		}
		switch {
		case r < 0:
			out = append(out, e)
		case !newer(out[r], e):
			continue
		case e.Desc != "" || e.State != out[r].State || e.Start != out[r].Start:
			out[r] = e
		}
		if w >= 0 && out[w].Start <= e.Start {
			out = append(out[:w], out[w+1:]...)
		}
	}
	return out
}

// shownParts is what counts of each part, one entry for each context and workflow: the try that
// waits when it started later than the newest result (ci-gate counts it as not ended), else the
// result. The writers and the gate see only these; the result behind a waiting try stays in the
// file.
func shownParts(all []share) []share {
	var out []share
	for i, e := range all {
		r, w := partsOf(all, e.Context, e.Workflow)
		if i == w && (r < 0 || e.Start > all[r].Start) || i == r && (w < 0 || all[w].Start <= e.Start) {
			out = append(out, e)
		}
	}
	return out
}

// ledgerKeep is how long the ledger of a commit is kept after its last entry.
const ledgerKeep = 30 * 24 * time.Hour

// recordParts merges next into the ledger file of the commit and returns what then counts of the
// contexts next names (shownParts), after it the tries of next's parts that waited until then. Both
// are of one moment, under the ledger's lock.
func recordParts(dir, sha string, next []share) ([]share, error) {
	// Entries go through their line form, so that a context reads the same here and over ssh.
	next = readParts(lines(next))
	asked, part := map[string]bool{}, map[string]bool{}
	for _, e := range next {
		asked[e.Context], part[e.Context+"\t"+e.Workflow] = true, true
	}
	var out, before []share
	all, err := changeLedger(dir, sha, func(have []share) []share {
		for _, e := range shownParts(have) {
			if waits(e) && part[e.Context+"\t"+e.Workflow] {
				before = append(before, share{e.Context, e.Workflow, e.Start, waited, ""})
			}
		}
		return mergeParts(have, next)
	})
	if err != nil {
		return nil, err
	}
	for _, e := range shownParts(all) {
		if asked[e.Context] {
			out = append(out, e)
		}
	}
	return append(out, before...), nil
}

func lines(parts []share) string {
	var b strings.Builder
	for _, e := range parts {
		b.WriteString(e.line())
	}
	return b.String()
}

// changeLedger rewrites the ledger file of the commit under its lock and returns its new entries.
func changeLedger(dir, sha string, change func(have []share) []share) ([]share, error) {
	unlock, err := lockHead(dir, sha)
	if err != nil {
		return nil, err
	}
	defer unlock()
	path := filepath.Join(dir, sha+".tsv")
	b, err := os.ReadFile(path) //nolint:gosec // G304: the ledger of a commit in the ledger folder
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err != nil {
		sweepLedgers(dir, time.Now().Add(-ledgerKeep))
	}
	all := change(readParts(string(b)))
	text := lines(all)
	if text == string(b) {
		return all, nil
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return nil, err
	}
	return all, os.Rename(tmp, path)
}

// sweepLedgers removes the ledgers (and their locks) nobody wrote since before.
func sweepLedgers(dir string, before time.Time) {
	old, _ := filepath.Glob(filepath.Join(dir, "*.tsv"))
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && st.ModTime().Before(before) {
			_ = os.Remove(f)
			_ = os.Remove(strings.TrimSuffix(f, ".tsv") + ".lock")
		}
	}
}

// ledger reaches the ledger of one commit.
type ledger struct {
	// exchange records parts and returns what the ledger then has of their contexts, and which of the
	// parts waited until then (waited).
	exchange func([]share) ([]share, error)
	mu       sync.Mutex
	down     bool // it did not answer: this program asks it no more
}

const (
	ledgerDir = "/var/lib/ci/ledger"
	// ledgerTimeout is the limit of one question to the ledger of another machine. The watchers of
	// a machine wait for each other's reports, so it is short.
	ledgerTimeout = 5 * time.Second
)

// newLedger is the ledger of the commit on the home machine of the machines file; without such a
// file on this machine.
func newLedger(machines, key, sha string) *ledger {
	list, _ := os.ReadFile(machines) //nolint:gosec // G304: the machines file; missing: this machine alone
	name, addr := homeOf(string(list))
	l := &ledger{}
	if name == "" || name == machineName() {
		l.exchange = func(ps []share) ([]share, error) { return recordParts(ledgerDir, sha, ps) }
		return l
	}
	l.exchange = func(ps []share) ([]share, error) {
		if addr == "" || addr == "local" {
			return nil, fmt.Errorf("no address of the home machine %s in %s", name, machines)
		}
		var in, out, errOut bytes.Buffer
		for _, e := range ps {
			in.WriteString(e.line())
		}
		ctx, cancel := context.WithTimeout(context.Background(), ledgerTimeout)
		defer cancel()
		ssh := sshCommand(key)
		a := append(append([]string{}, ssh[1:]...), "root@"+addr, "/usr/local/bin/ownci", "ledger", "-sha", sha)
		cmd := exec.CommandContext(ctx, ssh[0], a...) //nolint:gosec // G204: ssh to the home machine of the machines file
		cmd.Stdin, cmd.Stdout, cmd.Stderr = &in, &out, &errOut
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("the ledger on the home machine %s: %v %s", name, err, strings.TrimSpace(errOut.String()))
		}
		return readParts(out.String()), nil
	}
	return l
}

// record exchanges parts with the ledger; false: it does not answer. It is then left alone until
// this program ends: a watcher pays for a ledger out of reach once, not at each report. The next
// program of the run asks afresh, so that ownci restate records at the end what was left out.
func (l *ledger) record(ps []share) ([]share, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down {
		return nil, false
	}
	got, err := l.exchange(ps)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownci: posting without the ledger:", err)
		l.down = true
		return nil, false
	}
	return got, true
}

// withLedger gives a poster that really posts the ledger of its commit.
func (p *poster) withLedger() *poster {
	if !p.dry {
		p.led = newLedger("/etc/ownci/machines", "/root/.ssh/ownci_workers", p.sha)
	}
	return p
}

// contextState is the state and description of a context from its parts: the worst of them
// (failure or error, then pending, then success). others are parts the ledger does not have, by
// workflow, with the state this machine knows ("" is pending): a shared status is never success
// from one part alone. The description ends with that of the part of workflow own, when it has one.
func contextState(parts []share, others map[string]string, own string) (string, string) {
	states, desc, try := map[string]string{}, "", int64(0)
	for f, s := range others {
		if s == "" {
			s = "pending"
		}
		states[fileName(stem(f))] = s
	}
	for _, e := range parts {
		states[fileName(stem(e.Workflow))] = e.State
		if waits(e) {
			try = max(try, e.Start)
		}
		if desc == "" || e.Workflow == own {
			desc = e.Desc
		}
	}
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	rank := map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}
	agg, list := "success", []string{}
	for i, n := range names {
		if i == 0 || rank[states[n]] > rank[agg] {
			agg = states[n]
		}
		list = append(list, n+" "+states[n])
	}
	if desc == "" {
		desc = agg
	}
	if len(names) > 1 {
		desc = fmt.Sprintf("%s (%s); %s", agg, strings.Join(list, ", "), desc)
	}
	if agg == "pending" {
		desc = waitsFor(desc, try)
	}
	return agg, desc
}

// postFunc writes one status: context, state, description, target URL.
type postFunc func(context, state, description, targetURL string) error

// convergeTries bounds the posts of one report while other runs keep writing the same contexts.
const convergeTries = 5

// postNewest records the parts and posts each of their contexts as the ledger then has it, until
// a look after the posts finds nothing moved. others names the parts of a context that belong to
// it whether the ledger has them or not; only filters what is posted (nil: everything). False:
// the ledger did not answer before anything was posted, the caller posts what it knows itself.
func (p *poster) postNewest(mine []share, others func(context string) map[string]string, only func(context string, parts []share) bool) bool {
	return p.postNewestBy(p.post, mine, others, only, nil)
}

// postNewestBy is postNewest with the way each status is posted, post or postNote, and with stands:
// it says of the start of a try that this run posted it pending. Where such a try waited in the
// ledger until a pending of mine took its place, that pending is recorded and not posted: a try that
// waits took the place of a try that waits, so the state of the context is what it was, and the run's
// first post of it stands. A post of another run after that is that run's to repair: it looks again
// and finds this try. Where the ledger does not say what waited (an older program on its machine),
// the pending is posted.
func (p *poster) postNewestBy(post postFunc, mine []share, others func(context string) map[string]string, only func(context string, parts []share) bool, stands func(start int64) bool) bool {
	if p.led == nil || len(mine) == 0 {
		return false
	}
	if p.cancelled.Load() {
		return true // the run was told to stop: it records and posts nothing more
	}
	own, asked := map[string]string{}, map[string]string{}
	var order []string
	for _, e := range mine {
		asked[e.Context+"\t"+e.Workflow] = e.State
		if _, ok := own[e.Context]; !ok {
			order = append(order, e.Context)
		}
		own[e.Context] = e.Workflow
	}
	posted := map[string]string{}
	for i := 0; i < convergeTries; i++ {
		all, ok := p.led.record(mine)
		if !ok {
			return i > 0
		}
		by, said := map[string][]share{}, map[string]bool{}
		for _, e := range all {
			if e.State != waited {
				by[e.Context] = append(by[e.Context], e)
			} else if i == 0 && stands != nil && asked[e.Context+"\t"+e.Workflow] == "pending" && stands(e.Start) {
				said[e.Context] = true
			}
		}
		moved := false
		for _, c := range order {
			if only != nil && !only(c, by[c]) {
				continue
			}
			state, desc := contextState(by[c], others(c), own[c])
			if said[c] {
				fmt.Printf("(recorded, stands pending) status %s: %s\n", c, desc)
				continue
			}
			if posted[c] == state+"\t"+desc {
				continue
			}
			if err := post(c, state, desc, ""); err != nil {
				fmt.Fprintln(os.Stderr, "ownci:", err) // ownci restate posts it again (restate.go)
				continue
			}
			posted[c], moved = state+"\t"+desc, true
		}
		if !moved {
			break
		}
	}
	return true
}

// runLedger is the home machine's side: it records the parts of its standard input in the ledger
// of the commit and prints what the ledger then has of their contexts.
func runLedger(args []string) error {
	fs := flag.NewFlagSet("ledger", flag.ContinueOnError)
	sha := fs.String("sha", "", "the commit")
	dir := fs.String("dir", ledgerDir, "folder of the ledgers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || strings.ContainsAny(*sha, "/.") {
		return fmt.Errorf("usage: ownci ledger -sha S < lines of context, workflow, start, state, description")
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	got, err := recordParts(*dir, *sha, readParts(string(b)))
	if err != nil {
		return err
	}
	for _, e := range got {
		fmt.Print(e.line())
	}
	return nil
}
