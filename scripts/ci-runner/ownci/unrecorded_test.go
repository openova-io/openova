package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// A result nobody can know is never taken for a green: a combination that started and has no end
// when the workflow runs again, and a run whose results are not in the ledger.

// deaf is a ledger that does not answer.
func deaf() *ledger {
	return &ledger{exchange: func([]share) ([]share, error) { return nil, errors.New("no answer") }}
}

// The first attempt ends while leg a signs: leg b failed in a setup step, or the disk was full.
// What a signed is not listed again, so the second attempt's matrix holds b only.
func TestAStartedCombinationWithoutAnEndIsNotDroppedByASmallerMatrix(t *testing.T) {
	const (
		a, b = `{"ref":"a","digest":"1"}`, `{"ref":"b","digest":"2"}`
		ok   = `"msg":"Job succeeded","jobResult":"success"`
		fail = `"msg":"Job failed","jobResult":"failure"`
	)
	stage := jobLine("stage", "{}", ok)
	for name, c := range map[string]struct {
		free float64
		step string
		want error
	}{
		"a setup step failed": {100, "Install oras v1.2.2", errRunAgain},
		"the disk was full":   {1, "Sign with the release key and attest", errDiskFull},
	} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tstage\tfull\tstage\t-\t-\tx\n"+
			"run\tr1-retry.yaml\tsign\tfull\t"+signName+"\t-\tstage\tx\n", 0o600)
		w := watcherFor(t, dir, "r1-retry.yaml", 1, 1, c.free, signJobs()...)
		feedLines(w, stage,
			jobLine("sign", b, `"msg":"  ❌  Failure - Main `+c.step+` [1s]"`), jobLine("sign", b, fail),
			jobLine("sign", a, `"msg":"⭐ Run Set up job"`), jobLine("sign", a, `"msg":"⭐ Run Main Sign with the release key and attest"`))
		if err := w.finish(1, ""); !errors.Is(err, c.want) {
			t.Fatalf("%s: attempt 1: %v, want %v", name, err, c.want)
		}
		w = watcherFor(t, dir, "r1-retry.yaml", 2, 2, 100, signJobs()...)
		feedLines(w, stage, jobLine("sign", b, ok))
		if err := w.finish(0, ""); err != nil {
			t.Fatalf("%s: attempt 2: %v", name, err)
		}
		if err := check(dir); err == nil {
			t.Errorf("%s: the verdict of run-push.sh passed a combination that started and never ended", name)
		}
		if code, out := chainVerdict(t, chainLog(t, chainDone, dir)); code != chainRed || !strings.Contains(out, "sign a@1: error") {
			t.Errorf("%s: chain-judge %d, want %d with the combination:\n%s", name, code, chainRed, out)
		}
		// A later attempt that ran it has the word.
		w = watcherFor(t, dir, "r1-retry.yaml", 2, 3, 100, signJobs()...)
		feedLines(w, stage, jobLine("sign", a, ok))
		if err := w.finish(0, ""); err != nil {
			t.Fatalf("%s: attempt 3: %v", name, err)
		}
		if err := check(dir); err != nil {
			t.Errorf("%s: the combination passed in attempt 3: %v", name, err)
		}
	}
}

// headRun is one run of a head: its parts of the check "x" by workflow, and whether its watchers
// and its end reach the ledger.
type headRun struct {
	start      int64
	parts      map[string]string
	watch, end bool
	results    string
	watchers   map[string]*watcher
}

type head struct {
	t      *testing.T
	c      *commitPage
	p      *poster
	dir    string
	files  []string
	shared map[string][]string
}

func newHead(t *testing.T, files ...string) *head {
	c, p := commitWith(t, time.Now(), nil)
	h := &head{t: t, c: c, p: p, dir: t.TempDir(), files: files}
	if len(files) > 1 {
		h.shared = map[string][]string{"x": files}
	}
	return h
}

func (h *head) ledger(reached bool) *ledger {
	if reached {
		return ledgerIn(h.dir)
	}
	return deaf()
}

// do is one event of a run (p: every part begins, r: every part has its result, e: the run ends as
// run-pr.sh does). What it posts is posted at the time given.
func (h *head) do(r *headRun, event byte, now time.Time) {
	was := map[string]map[string]string{}
	for c, s := range h.c.statuses {
		was[c] = s
	}
	if r.watchers == nil {
		r.watchers = map[string]*watcher{}
		r.results = filepath.Join(h.t.TempDir(), "results.tsv")
	}
	var jobs []selJob
	for _, f := range h.files {
		state, ok := r.parts[f]
		if !ok {
			continue
		}
		j := selJob{ID: "x", File: f, Name: "x"}
		jobs = append(jobs, j)
		w := r.watchers[f]
		if w == nil {
			w = &watcher{p: at(h.p, h.ledger(r.watch)), logdir: filepath.Dir(r.results), results: r.results, workflow: f, began: r.start, shared: h.shared, try: 1}
			if len(r.parts) < 2 {
				w.shared = nil // a run by name selects its own workflow only
			}
			_ = os.MkdirAll(filepath.Join(w.logdir, "state"), 0o750)
			r.watchers[f] = w
			w.result("", "", "start", 0, "")
		}
		switch event {
		case 'p':
			w.report(&entry{job: &j, context: "x"}, "pending", "running")
		case 'r':
			w.result("x", "x", state, 1, f+".log")
			w.report(&entry{job: &j, context: "x"}, state, state+"; log "+f+".log")
		}
	}
	if event == 'e' {
		for i := 0; i < 2; i++ {
			if err := restate(at(h.p, h.ledger(r.end)), jobs, r.results); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	for c, s := range h.c.statuses {
		if old := was[c]; old == nil || fmt.Sprintf("%p", old) != fmt.Sprintf("%p", s) {
			s["updated_at"] = now.UTC().Format(time.RFC3339)
		}
	}
}

// orders are the ways the events of an older run (P, R, E) and of a newer one (p, r, e) follow each
// other, the older run first.
func orders() []string {
	var out []string
	var walk func(s, a, b string)
	walk = func(s, a, b string) {
		if a == "" && b == "" {
			out = append(out, s)
			return
		}
		if a != "" {
			walk(s+a[:1], a[1:], b)
		}
		if b != "" && s != "" {
			walk(s+b[:1], a, b[1:])
		}
	}
	walk("", "PRE", "pre")
	return out
}

// killedToo adds, to each order, the one in which the older run has no end and the one in which the
// newer has none.
func killedToo(all []string) []string {
	out := slices.Clone(all)
	for _, o := range all {
		out = append(out, strings.Replace(o, "E", "", 1), strings.Replace(o, "e", "", 1))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Every order of two runs of a head, every pair of results, the ledger reached or not by the
// watchers and at the end of each, and either of them killed after its results, before its end. At
// the end of each run (that is when the gate is judged; after a kill, when any other run judges it)
// it is not success while the newest try of a workflow is red or goes on, and one run again that
// reaches the ledger makes it success.
func TestTheGateIsNeverGreenOverAResultThatIsNotKnown(t *testing.T) {
	const a, b = "a.yaml", "b.yaml"
	now := time.Now()
	ms := func(m int) int64 { return now.Add(time.Duration(-m) * time.Minute).UnixMilli() }
	for name, c := range map[string]struct{ old, new []string }{
		"one workflow":                    {[]string{a}, []string{a}},
		"two that share the check":        {[]string{a, b}, []string{a, b}},
		"two, and one of them runs again": {[]string{a, b}, []string{a}},
	} {
		for _, order := range killedToo(orders()) {
			t.Run(name+" "+order, func(t *testing.T) {
				t.Parallel()
				killed := len(order) < len("PREpre")
				for bits := 0; bits < 1<<(4+len(c.old)+len(c.new)); bits++ {
					n := 0
					bit := func() bool { n++; return bits>>(n-1)&1 == 1 }
					state := map[bool]string{true: "success", false: "failure"}
					older := &headRun{start: ms(60), parts: map[string]string{}, watch: bit(), end: bit()}
					newer := &headRun{start: ms(30), parts: map[string]string{}, watch: bit(), end: bit()}
					for _, f := range c.old {
						older.parts[f] = state[bit()]
					}
					for _, f := range c.new {
						newer.parts[f] = state[bit()]
					}
					h := newHead(t, c.old...)
					truth, from := map[string]string{}, map[string]*headRun{}
					posted := now.Add(-45 * time.Minute)
					scene := fmt.Sprintf("%s, %s: older %v (ledger %v, at its end %v), newer %v (ledger %v, at its end %v)",
						name, order, older.parts, older.watch, older.end, newer.parts, newer.watch, newer.end)
					for i, ev := range []byte(order) {
						r := older
						if ev >= 'a' {
							r, posted = newer, now.Add(-20*time.Minute)
						}
						ev |= 'a' - 'A'
						h.do(r, ev, posted)
						for f, s := range r.parts {
							if from[f] != nil && from[f].start > r.start {
								continue
							}
							if from[f] = r; ev == 'p' {
								s = "pending"
							}
							truth[f] = s
						}
						green := true
						for _, s := range truth {
							green = green && s == "success"
						}
						if (ev == 'e' || killed && i == len(order)-1) && !green && gateOf(t, h.p) == "success" {
							t.Fatalf("%s: the gate is success after %q, the newest results are %v", scene, ev, truth)
						}
					}
					if all := older.watch && older.end && newer.watch && newer.end; all {
						for ctx := range h.c.statuses {
							if ctx != "x" {
								t.Fatalf("%s: the ledger always answered and %q stands", scene, ctx)
							}
						}
					}
					again := &headRun{start: ms(10), parts: map[string]string{}, watch: true, end: true}
					for _, f := range c.old {
						again.parts[f] = "success"
					}
					for _, ev := range []byte("pre") {
						h.do(again, ev, now)
					}
					if g := gateOf(t, h.p); g != "success" {
						t.Fatalf("%s: one run again was green, the gate says %s: %v", scene, g, h.c.statuses)
					}
				}
			})
		}
	}
}

// What stands after a run that never reached the ledger, and what ends it.
func TestTheErrorOfAnUnrecordedRunEndsWithOneRunAgain(t *testing.T) {
	now := time.Now()
	ms := func(m int) int64 { return now.Add(time.Duration(-m) * time.Minute).UnixMilli() }
	run := func(h *head, start int64, reached bool, state string, parts ...string) {
		r := &headRun{start: start, parts: map[string]string{}, watch: reached, end: reached}
		for _, f := range parts {
			r.parts[f] = state
		}
		for _, ev := range []byte("pre") {
			h.do(r, ev, now)
			if s := h.c.statuses[markContext(parts[0])]["state"]; !reached && ev != 'e' && s != "pending" {
				t.Errorf("the run goes on without the ledger, its mark says %q", s)
			}
		}
	}
	h := newHead(t, "a.yaml", "b.yaml")
	run(h, ms(30), false, "success", "a.yaml", "b.yaml")
	for _, f := range h.files {
		s := h.c.statuses[markContext(f)]
		if s["state"] != "error" || !strings.Contains(s["description"], "run this workflow again; try ") || len([]rune(s["description"])) > maxDescription {
			t.Errorf("%s: %v", f, s)
		}
	}
	if n := h.c.posts[markContext("a.yaml")]; n != 2 {
		t.Errorf("%d postings of one mark, want pending and error", n)
	}
	// An older run that reaches the ledger ends no mark of a newer one.
	run(h, ms(60), true, "success", "a.yaml", "b.yaml")
	if g := gateOf(t, h.p); g != "failure" {
		t.Errorf("after the end of an older run the gate says %s", g)
	}
	// A run again of one workflow says nothing about the other.
	run(h, ms(20), true, "success", "a.yaml")
	if s, o := h.c.statuses[markContext("a.yaml")]["state"], h.c.statuses[markContext("b.yaml")]["state"]; s != "success" || o != "error" {
		t.Errorf("a.yaml ran again: its mark %s, that of b.yaml %s", s, o)
	}
	run(h, ms(10), true, "success", "b.yaml")
	if g := gateOf(t, h.p); g != "success" {
		t.Errorf("both ran again, the gate says %s: %v", g, h.c.statuses)
	}
}

// The forge refuses the mark while the run works: the run's own table still knows it at the end.
func TestARefusedMarkIsMadeUpForAtTheEnd(t *testing.T) {
	h := newHead(t, "a.yaml")
	r := &headRun{start: time.Now().Add(-time.Minute).UnixMilli(), parts: map[string]string{"a.yaml": "failure"}}
	c := markContext("a.yaml")
	for _, ev := range []byte("pr") {
		h.c.refuse[c] = true
		h.do(r, ev, time.Now())
	}
	if h.c.statuses[c] != nil || h.c.posts[c] != 2 {
		t.Fatalf("%d postings, %v", h.c.posts[c], h.c.statuses[c])
	}
	h.do(r, 'e', time.Now())
	if s := h.c.statuses[c]["state"]; s != "error" {
		t.Errorf("the mark says %q at the end, want error", s)
	}
}

// A posting from the ledger that is refused at the end leaves the mark an error; the look after it
// repeats the posting and ends the mark.
func TestAMarkOutlivesARefusedPosting(t *testing.T) {
	began := time.Now().Add(-time.Minute).UnixMilli()
	c, p := commitWith(t, time.Now(), map[string]string{"x": "success", markContext("x.yaml"): "pending"})
	c.statuses[markContext("x.yaml")]["description"] = withTry("no ledger", began)
	jobs, res := oneRun(t, "failure", began)
	led := ledgerIn(t.TempDir())
	c.refuse["x"] = true
	for i, want := range []string{"error", "success"} {
		if err := restate(at(p, led), jobs, res); err != nil {
			t.Fatal(err)
		}
		if s := c.statuses[markContext("x.yaml")]["state"]; s != want {
			t.Errorf("look %d: the mark says %s, want %s", i+1, s, want)
		}
	}
	if s := c.statuses["x"]["state"]; s != "failure" {
		t.Errorf("the commit says %s", s)
	}
}

// The first look of run-pr.sh comes while a host workflow still runs: its mark stays.
func TestTheMarkOfAWorkflowThatStillRunsStays(t *testing.T) {
	h := newHead(t, "a.yaml")
	r := &headRun{start: time.Now().Add(-time.Minute).UnixMilli(), parts: map[string]string{"a.yaml": "success"}, end: true}
	h.do(r, 'p', time.Now())
	h.do(r, 'e', time.Now())
	if s := h.c.statuses[markContext("a.yaml")]["state"]; s != "pending" {
		t.Errorf("no result yet, the mark says %s", s)
	}
	h.do(r, 'r', time.Now())
	h.do(r, 'e', time.Now())
	if g := gateOf(t, h.p); g != "success" {
		t.Errorf("it ended and reached the ledger, the gate says %s", g)
	}
}

// So does the mark of a workflow of which one job has its result and another has none yet.
func TestTheMarkOfAHalfFinishedWorkflowStays(t *testing.T) {
	began := time.Now().Add(-time.Minute).UnixMilli()
	c, p := commitWith(t, time.Now(), map[string]string{"x": "success", "y": "pending", markContext("a.yaml"): "pending"})
	for _, ctx := range []string{"y", markContext("a.yaml")} {
		c.statuses[ctx]["description"] = withTry("runs", began)
	}
	jobs := []selJob{{ID: "x", File: "a.yaml", Name: "x"}, {ID: "y", File: "a.yaml", Name: "y"}}
	res := filepath.Join(t.TempDir(), "results.tsv")
	lines := fmt.Sprintf("a.yaml\tx\tsuccess\t1\tl\t1\tx\t%d\n", began)
	write(t, res, lines, 0)
	led := ledgerIn(t.TempDir())
	for _, want := range []string{"pending", "success"} {
		if err := restate(at(p, led), jobs, res); err != nil {
			t.Fatal(err)
		}
		if s := c.statuses[markContext("a.yaml")]["state"]; s != want {
			t.Errorf("the mark says %s, want %s", s, want)
		}
		write(t, res, lines+fmt.Sprintf("a.yaml\ty\tsuccess\t1\tl\t1\ty\t%d\n", began), 0)
	}
}

// Three runs: the newest is red in the ledger, the oldest posts its green over it without the
// ledger, and the one between them, red too, ends last and ends the oldest one's mark. The green
// gives way there, else nothing at the commit would say that the newest run failed.
func TestAGreenGivesWayAtTheEndOfAnyRun(t *testing.T) {
	h := newHead(t, "a.yaml")
	now := time.Now()
	run := func(m int, reached bool, state string) *headRun {
		return &headRun{start: now.Add(time.Duration(-m) * time.Minute).UnixMilli(), parts: map[string]string{"a.yaml": state}, watch: reached, end: reached}
	}
	oldest, between, newest := run(60, false, "success"), run(30, true, "failure"), run(10, true, "failure")
	for _, s := range []struct {
		r      *headRun
		events string
	}{{between, "pr"}, {newest, "pre"}, {oldest, "pre"}, {between, "e"}} {
		for _, ev := range []byte(s.events) {
			h.do(s.r, ev, now)
		}
	}
	if s, g := h.c.statuses["x"]["state"], gateOf(t, h.p); s != "failure" || g != "failure" {
		t.Errorf("the newest run failed, the commit says %s and the gate %s", s, g)
	}
}

// The end of a run whose own watchers reached the ledger does not: its shared green may not cover
// the red a newer run posted, nor that one's pending.
func TestASharedGreenWithoutTheLedgerLeavesWhatANewerRunPosted(t *testing.T) {
	began := time.Now().Add(-time.Hour).UnixMilli()
	jobs := []selJob{{ID: "x", File: "a.yaml", Name: "x"}, {ID: "x", File: "b.yaml", Name: "x"}}
	for name, c := range map[string]struct {
		state, desc, want string
		posted            time.Duration // before now
	}{
		"a red posted since":           {"failure", "failure", "failure", 10 * time.Minute},
		"a red posted before it began": {"failure", "failure", "success", 2 * time.Hour},
		"a newer run's pending":        {"pending", withTry("running", began+90000), "pending", 0},
		"its own pending":              {"pending", withTry("running", began+60000), "success", 0},
		"a pending that names no try":  {"pending", "pending (a success, b pending); success; log a.log", "success", 0},
	} {
		page, p := commitWith(t, time.Now().Add(-c.posted), map[string]string{"x": c.state})
		page.statuses["x"]["description"] = c.desc
		res := filepath.Join(t.TempDir(), "results.tsv")
		write(t, res, fmt.Sprintf("a.yaml\tx\tsuccess\t1\tl\t1\tx\t%d\nb.yaml\tx\tsuccess\t1\tl\t1\tx\t%d\n", began, began+60000), 0)
		if err := restate(at(p, deaf()), jobs, res); err != nil {
			t.Fatal(err)
		}
		if got := page.statuses["x"]["state"]; got != c.want {
			t.Errorf("%s: the commit says %s, want %s", name, got, c.want)
		}
	}
}

// The contexts run-pr.sh and poll.sh give to ownci gate -exclude hold the mark of an install check
// beside its own, and that of no other workflow, nor of one that has a judged job selected too;
// an install check whose own inputs the pull request changes (the run's install-own.txt) is
// judged, with its mark.
func TestTheMarkOfAnInstallCheckIsNotJudged(t *testing.T) {
	line := regexp.MustCompile(`(?s)excl="\$\((awk .*?paste -s -d, -)\)"`)
	dir := t.TempDir()
	put(t, filepath.Join(dir, "host-jobs.txt"), "# text install\nin.yaml up install\nhost.yaml up\nhalf.yaml up install tests/half/**\n", 0o600)
	put(t, filepath.Join(dir, "sel.tsv"), "run\tin.yaml\tup\thost\tinstall it\nrun\thost.yaml\tup\thost\tmesh\nskip\tin.yaml\tother\tlight\tother\n"+
		"run\thalf.yaml\tup\thost\tinstall half\nrun\thalf.yaml\thermetic\tlight\thermetic\n", 0o600)
	for _, own := range []string{"# end\n", "in.yaml\n# end\n"} {
		put(t, filepath.Join(dir, "install-own.txt"), own, 0o600)
		for _, f := range []string{"run-pr.sh", "poll.sh"} {
			m := line.FindStringSubmatch(slurp(t, filepath.Join("..", f)))
			if m == nil {
				t.Fatalf("%s: no list of contexts that are not judged", f)
			}
			cmd := exec.Command("sh", "-c", `here="$1"; run="$1"; sel="$1/sel.tsv"; `+ //nolint:gosec // G204: the line of the script under test
				strings.ReplaceAll(m[1], "$run/selection-all.tsv", "$sel"), "sh", dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v %s", f, err, out)
			}
			got := contextSet(string(out))
			if own == "# end\n" && (len(got) != 3 || !got["install it"] || !got["install half"] || !got[markContext("in.yaml")]) {
				t.Errorf("%s: not judged: %q", f, out)
			}
			if own != "# end\n" && (len(got) != 1 || !got["install half"]) {
				t.Errorf("%s, with the own inputs of in.yaml changed: not judged: %q", f, out)
			}
		}
	}
}

// The end of the newer run reaches the ledger, but the commit cannot be read while its results are
// compared and can be a moment later: the older green is not seen, so the mark is not ended.
func TestTheMarkStaysWhenTheCommitCouldNotBeCompared(t *testing.T) {
	t.Parallel() // four reads that fail take 30 seconds
	h := newHead(t, "a.yaml")
	now := time.Now()
	newer := &headRun{start: now.Add(-30 * time.Minute).UnixMilli(), parts: map[string]string{"a.yaml": "failure"}, end: true}
	older := &headRun{start: now.Add(-time.Hour).UnixMilli(), parts: map[string]string{"a.yaml": "success"}, watch: true, end: true}
	for _, ev := range []byte("pr") {
		h.do(newer, ev, now)
	}
	for _, ev := range []byte("pre") {
		h.do(older, ev, now)
	}
	p := at(h.p, ledgerIn(h.dir))
	p.client = &http.Client{Transport: &unreadable{h.p.client.Transport, 4}}
	jobs := []selJob{{ID: "x", File: "a.yaml", Name: "x"}}
	if err := restate(p, jobs, newer.results); err != nil {
		t.Fatal(err)
	}
	if g := gateOf(t, h.p); g == "success" {
		t.Errorf("the newest run is red, the gate says %s: %v", g, h.c.statuses)
	}
	if err := restate(at(h.p, ledgerIn(h.dir)), jobs, newer.results); err != nil {
		t.Fatal(err)
	}
	if s, m := h.c.statuses["x"]["state"], h.c.statuses[markContext("a.yaml")]["state"]; s != "failure" || m != "success" {
		t.Errorf("the next look: the commit says %s, the mark %s", s, m)
	}
}

// unreadable refuses the next n reads.
type unreadable struct {
	next http.RoundTripper
	n    int
}

func (u *unreadable) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && u.n > 0 {
		u.n--
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}
	return u.next.RoundTrip(r)
}

// end-run.sh makes every pending status an error whose description names no try. Such a mark is
// ended by a run that began after it, not by an older one, whether that reaches the ledger or not.
func TestAMarkThatNamesNoTryOutlastsAnOlderRun(t *testing.T) {
	now := time.Now()
	run := func(m int, watch bool, state string) *headRun {
		return &headRun{start: now.Add(time.Duration(-m) * time.Minute).UnixMilli(), parts: map[string]string{"a.yaml": state}, watch: watch, end: true}
	}
	for _, reached := range []bool{true, false} {
		h := newHead(t, "a.yaml")
		older, newer := run(60, reached, "success"), run(30, false, "failure")
		h.do(older, 'p', now)
		h.do(newer, 'p', now)
		h.do(newer, 'r', now)
		c := markContext("a.yaml")
		if err := at(h.p, nil).post(c, "error", "timed out on the runner", ""); err != nil {
			t.Fatal(err)
		}
		h.c.statuses[c]["updated_at"] = now.Add(-10 * time.Minute).UTC().Format(time.RFC3339)
		h.do(older, 'r', now)
		h.do(older, 'e', now)
		if g := gateOf(t, h.p); g != "failure" {
			t.Errorf("ledger reached by the older run %v: the newest run is red, the gate says %s: %v", reached, g, h.c.statuses)
		}
		again := run(1, true, "success")
		for _, ev := range []byte("pre") {
			h.do(again, ev, now)
		}
		if g := gateOf(t, h.p); g != "success" {
			t.Errorf("a run that began after the error was green, the gate says %s: %v", g, h.c.statuses)
		}
	}
}
