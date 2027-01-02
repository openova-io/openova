package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A green round means that every selected check ran (FND-726): the list of checks is whole or the round
// is red, no job writes over the runner's own marks, and no older green stays over a check that runs.

// fullAfter takes n bytes and then has no room, as a full disk.
type fullAfter struct{ n int }

var errFull = errors.New("no space left on device")

func (f *fullAfter) Write(b []byte) (int, error) {
	if len(b) > f.n {
		n := f.n
		f.n = 0
		return n, errFull
	}
	f.n -= len(b)
	return len(b), nil
}

func TestAListOfChecksThatWasCutOffIsAnError(t *testing.T) {
	one := selection{Decision: "run", File: "a.yaml", JobID: "a", Mode: "light", Name: "a", MatrixKeys: "-", Needs: "-", Reason: "x"}
	short, long := []selection{one}, make([]selection, 500)
	for i := range long {
		long[i] = one
	}
	for name, c := range map[string]struct {
		sels []selection
		room int
		cut  bool
	}{
		"a short list, no room at all":          {short, 0, true},
		"a long list, room for its first part":  {long, 5000, true},
		"a long list, the last byte is missing": {long, 500*len("run\ta.yaml\ta\tlight\ta\t-\t-\tx\n") - 1, true},
		"room for all of it":                    {long, 1 << 20, false},
		"no check is selected, no room":         {nil, 0, true},
		"no check is selected":                  {nil, 100, false},
	} {
		if err := writeSelection(&fullAfter{c.room}, c.sels, true); errors.Is(err, errFull) != c.cut {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAJobMayNotTakeTheNameOfAMark(t *testing.T) {
	for name, refused := range map[string]bool{
		"ownci secret-leak":                  true,
		"ownci  secret-leak again":           true,
		"Ownci Secret-Leak":                  true,
		"ownci ledger (a.yaml)":              true,
		"ownci ${{ matrix.what }}":           true,
		"${{ matrix.what }}":                 true,
		"ownci led${{ matrix.rest }} x":      true,
		"ownci built and tested":             false,
		"ownci publishes ${{ matrix.what }}": false,
		"secret-leak":                        false,
		"test ${{ matrix.what }}":            false,
		"ci-gate":                            false,
	} {
		raw, err := json.Marshal(map[string]any{
			"on": map[string]any{"pull_request": nil}, "jobs": map[string]any{"a": map[string]any{"name": name}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for event, asked := range map[string]bool{"pull_request": true, "push": false} {
			eventName = event
			raw := bytes.ReplaceAll(raw, []byte(`"pull_request":`), []byte(`"`+event+`":`))
			s, err := selectWorkflow("x.yaml", raw, nil, "main", "synchronize", nil)
			eventName = "pull_request"
			if err != nil || len(s) != 1 || s[0].Decision != "run" || (s[0].Mode == modeRefused) != (refused && asked) ||
				(s[0].Name == strings.Join(strings.Fields(name), " ")) == (refused && asked) || markLike(s[0].Name) != "" && asked {
				t.Errorf("%s, %q: %+v, %v, want refused %v", event, name, s, err, refused && asked)
			}
		}
	}
	if markLike(markContext("x.yaml")) == "" || markLike(leakMark) == "" {
		t.Error("a mark is not like a mark")
	}
	if b, err := os.ReadFile("../leak-check.sh"); err != nil || !strings.Contains(string(b), `-context "`+leakMark+`"`) {
		t.Errorf("leak-check.sh writes another mark than %q (%v)", leakMark, err)
	}
}

// The second step of run-pr.sh, as it is in the file, with a stand-in for ownci.
func TestTheRoundEndsRedWithoutAWholeList(t *testing.T) {
	b, err := os.ReadFile("../run-pr.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, step, _ := strings.Cut(string(b), "\n# A list that is not whole")
	step, _, ok := strings.Cut(step, "\nlog \"base $base_sha;")
	if !ok {
		t.Fatal("run-pr.sh has no such step")
	}
	const list = `printf 'run\ta.yaml\ta\tlight\ta\t-\t-\tx\nskip\tb.yaml\t-\tnone\t-\t-\t-\tx\nrun\tc.yaml\tc\tlight\tc\t-\t-\tx\n'`
	for name, c := range map[string]struct {
		sel, only, before string
		red               bool
		files             string
		all               bool // the run folder has the whole list under its name
	}{
		"whole":                     {list, "", "", false, "a.yaml c.yaml", true},
		"whole, one workflow named": {list, "c.yaml", "", false, "c.yaml", true},
		"cut off":                   {list + "; exit 1", "", "", true, "", false},
		"the copy has no room":      {list, "", `ln -s /dev/full "$run/selection.tsv.new"`, true, "", true},
		"killed while it writes":    {list + `; kill -KILL "$PPID"`, "", "", true, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stub := "#!/bin/sh\n[ \"$1\" = select ] || { echo \"$*\" >> \"$LAB/said\"; exit 0; }\n" + c.sel + "\n"
			if err := os.WriteFile(filepath.Join(dir, "ownci"), []byte(stub), 0o700); err != nil { //nolint:gosec // G306: a program of this test
				t.Fatal(err)
			}
			script := "set -eu\nlog() { :; }\nrun=\"$LAB\" src=s base_ref=main here=h REPO=o/r head_sha=s only='" + c.only + "'\n" + c.before + "\n#" + step + "\necho went on >> \"$LAB/said\"\n"
			write(t, filepath.Join(dir, "step.sh"), script, 0)
			cmd := exec.Command("sh", filepath.Join(dir, "step.sh")) //nolint:gosec // G204: the test's own script
			cmd.Env = append(os.Environ(), "LAB="+dir, "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			said, _ := os.ReadFile(filepath.Join(dir, "said")) //nolint:gosec // G304: a file of this test
			if (err != nil) != c.red || c.red == strings.Contains(string(said), "went on") ||
				c.red != strings.Contains(string(said), "-context ci-gate -state error") && !strings.Contains(c.sel, "kill") {
				t.Errorf("ended %v, said %q: %s", err, said, out)
			}
			// The poll takes the list of the newest run folder that has one (poll.sh).
			if _, err := os.Stat(filepath.Join(dir, "selection-all.tsv")); (err == nil) != c.all {
				t.Errorf("the whole list is there: %v, want %v", err == nil, c.all)
			}
			if c.red {
				if _, err := os.Stat(filepath.Join(dir, "selection.tsv")); err == nil {
					t.Error("the run has a list of what it takes on")
				}
				return
			}
			sel, err := readSelection(filepath.Join(dir, "selection.tsv"))
			var files []string
			for _, j := range sel {
				files = append(files, j.File)
			}
			if err != nil || strings.Join(files, " ") != c.files {
				t.Errorf("the round takes %v, want %s (%v)", files, c.files, err)
			}
		})
	}
}

// page is a commit with the statuses given, which a post replaces; onPost runs before each post is kept.
type page struct {
	at     []commitStatus
	posts  []string
	reads  int
	onPost func()
}

func (p *page) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		p.reads++
		b, _ := json.Marshal(map[string]any{"total_count": len(p.at), "statuses": p.at})
		_, _ = w.Write(b)
		return
	}
	var s commitStatus
	_ = json.NewDecoder(r.Body).Decode(&s)
	if p.onPost != nil {
		p.onPost()
		p.onPost = nil
	}
	p.posts = append(p.posts, s.Context+" "+s.State)
	p.at = slices.DeleteFunc(p.at, func(o commitStatus) bool { return o.Context == s.Context })
	p.at = append(p.at, s)
	w.WriteHeader(http.StatusCreated)
}

func (p *page) poster(t *testing.T) *poster {
	t.Helper()
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	t.Setenv("OWNCI_BUDGET_FILE", filepath.Join(t.TempDir(), "run", "budget"))
	q := newPoster("o/r", "sha", token, false)
	q.client = &http.Client{Transport: throughPage{p}}
	return q
}

type throughPage struct{ p *page }

func (a throughPage) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	a.p.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func TestThePollTakesAnOlderGreenBackFromACheckThatRuns(t *testing.T) {
	green := share{sharedName, "a.yaml", 1000, "success", "green"}
	wait := share{sharedName, "a.yaml", 2000, "pending", "runs; try 2000"}
	stands := func(state, desc string) []commitStatus {
		return []commitStatus{{Context: sharedName, State: state, Description: desc}}
	}
	for _, c := range []struct {
		name  string
		parts []share
		at    []commitStatus
		keep  map[string]bool
		posts []string
		reads int
	}{
		{"an older green stands over the wait", []share{green, wait}, stands("success", "green"), nil, []string{sharedName + " pending"}, 1},
		{"the wait stands", []share{green, wait}, stands("pending", "runs; try 2000"), nil, nil, 1},
		{"an older red stands, which merges nothing", []share{green, wait}, stands("failure", "red"), nil, nil, 1},
		{"nothing waits: no read", []share{green}, stands("success", "green"), nil, nil, 0},
		{"the newer try has ended", []share{{sharedName, "a.yaml", 2000, "success", "green"}, {sharedName, "a.yaml", 1500, "pending", "runs"}}, stands("success", "green"), nil, nil, 0},
		{"the round left the install check out", []share{green, wait}, stands("success", installSkipped+" after merges, not on a pull request"), nil, nil, 1},
		{"what the gate does not judge", []share{green, wait}, stands("success", "green"), map[string]bool{sharedName: true}, nil, 0},
		{"its workflow reports without the ledger", []share{green, wait}, append(stands("success", "green"), commitStatus{Context: markContext("a.yaml"), State: "pending"}), nil, nil, 1},
		{"... and its mark has ended", []share{green, wait}, append(stands("success", "green"), commitStatus{Context: markContext("a.yaml"), State: "success"}), nil, []string{sharedName + " pending"}, 1},
		{"two workflows share the check", []share{{sharedName, "b.yaml", 900, "success", "green"}, green, wait}, stands("success", "green"), nil, []string{sharedName + " pending"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, p := t.TempDir(), &page{at: c.at}
			partsIn(t, dir, c.parts...)
			q := p.poster(t)
			if err := takeBack(q, dir, nil, c.keep); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.posts, c.posts) || p.reads != c.reads {
				t.Errorf("posted %v after %d reads, want %v after %d", p.posts, p.reads, c.posts, c.reads)
			}
			// The next poll finds it done.
			p.posts = nil
			if err := takeBack(q, dir, nil, c.keep); err != nil || len(p.posts) != 0 {
				t.Errorf("the next poll posted %v (%v)", p.posts, err)
			}
		})
	}
	if b, err := os.ReadFile("../run-pr.sh"); err != nil || !strings.Contains(string(b), `-description "`+installSkipped) {
		t.Errorf("run-pr.sh does not begin the text of a check it leaves out with %q (%v)", installSkipped, err)
	}
}

// The newer try ends while the poll posts its wait: its own result stands in the end, not the wait.
func TestATryThatEndsWhileItsWaitIsPostedKeepsItsResult(t *testing.T) {
	for _, state := range []string{"success", "failure"} {
		dir := t.TempDir()
		partsIn(t, dir, share{sharedName, "a.yaml", 1000, "success", "green"}, share{sharedName, "a.yaml", 2000, "pending", "runs; try 2000"})
		p := &page{at: []commitStatus{{Context: sharedName, State: "success"}}}
		p.onPost = func() { partsIn(t, dir, share{sharedName, "a.yaml", 2000, state, "ended"}) }
		if err := takeBack(p.poster(t), dir, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := p.at[len(p.at)-1].State; got != state {
			t.Errorf("%s stands, want %s (posted %v)", got, state, p.posts)
		}
	}
}

// What poll.sh calls for a head whose run goes on: no wait is ended, however old it is.
func TestSettleOfAHeadThatRunsEndsNoWait(t *testing.T) {
	dir, p := t.TempDir(), &page{at: []commitStatus{{Context: sharedName, State: "success"}}}
	partsIn(t, dir, share{sharedName, "a.yaml", 1000, "success", "green"}, share{sharedName, "a.yaml", 2000, "pending", "runs; try 2000"})
	token := p.poster(t).tokenFile
	before := http.DefaultTransport
	http.DefaultTransport = throughPage{p}
	t.Cleanup(func() { http.DefaultTransport = before })
	if err := runSettle([]string{"-repo", "o/r", "-sha", "sha", "-alive", "-dir", dir, "-token-file", token}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.posts, []string{sharedName + " pending"}) {
		t.Errorf("posted %v", p.posts)
	}
	if err := runSettle([]string{"-repo", "o/r", "-sha", "sha", "-dir", dir, "-token-file", token}); err == nil {
		t.Error("the end of a wait without the selection is no error")
	}
}

// A later run of the head left a list that is not whole. Its killed check's wait ends 12 hours later, and the
// poll gives that list to ownci settle: the head is never green by it, nor while a selected check is red or
// has no result.
func TestTheEndOfAWaitNeverTurnsARoundGreenByAListThatIsNotWhole(t *testing.T) {
	jobs := []selJob{{ID: "a", File: "a.yaml", Name: "a"}, {ID: "x", File: "x.yaml", Name: "x"}, {ID: "y", File: "y.yaml", Name: "y"}}
	whole := ended(selectionOf(jobs))
	for name, c := range map[string]struct{ list, x, y, want string }{
		"whole, a red and one that never ended": {whole, "failure", "", "failure"},
		"whole, one that never ended":           {whole, "success", "", "failure"},
		"whole, a red":                          {whole, "failure", "success", "failure"},
		"whole, all green":                      {whole, "success", "success", "success"},
		"cut in its second line":                {selectionOf(jobs[:1]) + "run\tx.ya", "failure", "", "failure"},
		"cut after its first line":              {selectionOf(jobs[:1]), "failure", "", "failure"},
		"cut, all that ran is green":            {selectionOf(jobs[:1]), "success", "success", "pending"},
		"cut in its end":                        {strings.TrimSuffix(whole, "\n"), "success", "success", "pending"},
		"something after its end":               {whole + "run\tz.ya", "success", "success", "pending"},
		"a line is lost in the middle":          {ended(selectionOf(jobs))[len(selectionOf(jobs[:1])):], "success", "success", "pending"},
		"an older runner's, without an end":     {selectionOf(jobs), "success", "success", "pending"},
		"cut to nothing":                        {"", "success", "success", "pending"},
	} {
		t.Run(name, func(t *testing.T) {
			work, dir, began := t.TempDir(), t.TempDir(), time.Now().Add(-14*time.Hour)
			ranIn(t, work, began, jobs, map[string]string{"a.yaml": "success", "x.yaml": c.x, "y.yaml": c.y})
			list := filepath.Join(runIn(t, work, began.Add(time.Hour)), "selection-all.tsv")
			write(t, list, c.list, 0)
			ms := began.UnixMilli()
			parts := []share{{"a", "a.yaml", ms, "success", "d"}, {"x", "x.yaml", ms, c.x, "d"}, {"y", "y.yaml", ms + 1, "pending", "runs"}}
			at := []commitStatus{{Context: "a", State: "success"}, {Context: "x", State: c.x}, {Context: "y", State: "pending"},
				{Context: "ci-gate", State: "error"}}
			if c.y != "" {
				parts = append(parts, share{"y", "y.yaml", ms, c.y, "d"})
			}
			partsIn(t, dir, parts...)
			p := &page{at: at}
			token, before := p.poster(t).tokenFile, http.DefaultTransport
			http.DefaultTransport = throughPage{p}
			t.Cleanup(func() { http.DefaultTransport = before })
			if err := runSettle([]string{"-repo", "o/r", "-sha", "sha", "-select", list, "-limit", "12h", "-dir", dir, "-token-file", token}); err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(p.at, func(s commitStatus) bool { return s.Context == "ci-gate" })
			if p.at[i].State != c.want {
				t.Errorf("ci-gate is %s: %s; want %s (posted %v)", p.at[i].State, p.at[i].Description, c.want, p.posts)
			}
		})
	}
}

// What ownci select prints with -all is whole for its reader, and a list of the run's own part is not one.
func TestTheWholeListSaysThatItIsWhole(t *testing.T) {
	one := selection{Decision: "run", File: "a.yaml", JobID: "a", Mode: "light", Name: "a", MatrixKeys: "-", Needs: "-", Reason: "x"}
	skipped := one
	skipped.Decision = "skip"
	for _, sels := range [][]selection{nil, {one}, {one, skipped}} {
		for _, all := range []bool{true, false} {
			f, b := filepath.Join(t.TempDir(), "list"), bytes.Buffer{}
			if err := writeSelection(&b, sels, all); err != nil {
				t.Fatal(err)
			}
			write(t, f, b.String(), 0)
			if whole, err := wholeList(f); err != nil || whole != all {
				t.Errorf("%d checks, all %v: whole %v, %v", len(sels), all, whole, err)
			}
			if jobs, err := readSelection(f); err != nil || len(jobs) != min(len(sels), 1) {
				t.Errorf("the end is read as a check: %v, %v", jobs, err)
			}
		}
	}
}

const ordinary = "    runs-on: ubuntu-latest\n    steps: [{run: 'true'}]\n"

// listOf is the selection of a repository with these workflows for a change of new.yaml.
func listOf(t *testing.T, event, anyPaths string, files map[string]string) map[string]selection {
	t.Helper()
	repo := t.TempDir()
	dir := filepath.Join(repo, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for f, text := range files {
		writeFile(t, filepath.Join(dir, f), text)
	}
	changed, out := filepath.Join(repo, "changed"), filepath.Join(repo, "out")
	writeFile(t, changed, ".github/workflows/new.yaml\n")
	f, err := os.Create(out) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = f
	err = runSelect([]string{"-repo", repo, "-changed", changed, "-event", event, "-any-paths", anyPaths, "-all"})
	os.Stdout, eventName, pathsNotApplied = stdout, "pull_request", map[string]bool{}
	_ = f.Close()
	if whole, werr := wholeList(out); err != nil || werr != nil || !whole {
		t.Fatalf("%s: no whole list: %v, %v", event, err, werr)
	}
	lines, err := readLines(out)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]selection{}
	for _, l := range lines[:len(lines)-1] {
		c := strings.Split(l, "\t")
		by[c[1]+" "+c[2]] = selection{Decision: c[0], File: c[1], JobID: c[2], Mode: c[3], Name: c[4], MatrixKeys: c[5], Reason: c[7]}
	}
	return by
}

// One job name in one workflow takes the list from no other: where nothing is posted at the head the name is
// taken as it is, and a pull request's round refuses that one workflow.
func TestOneRefusedNameStopsNoOtherWorkflow(t *testing.T) {
	const named = "jobs:\n  a:\n    name: ${{ matrix.image }} image\n    strategy: {matrix: {image: [x, y]}}\n" + ordinary + "  b:\n" + ordinary
	other := "on: {pull_request: , push: , workflow_dispatch: }\njobs:\n  end:\n" + ordinary
	for name, c := range map[string]struct {
		on, event, any string
		want           string // the decision and the mode of the job
		wantName       string
	}{
		"a push workflow in its pull request": {"{push: , workflow_dispatch: }", "pull_request", "", "", ""},
		"... on a push":                       {"{push: , workflow_dispatch: }", "push", "", "run light", "${{ matrix.image }} image"},
		"... on a dispatch":                   {"{push: , workflow_dispatch: }", "workflow_dispatch", "", "run light", "${{ matrix.image }} image"},
		"a check of a pull request":           {"{pull_request: , push: }", "pull_request", "", "run refused", "refused: new.yaml a"},
		"... on a push, too":                  {"{pull_request: , push: }", "push", "", "run light", "${{ matrix.image }} image"},
		"... named by run-main.sh":            {"{pull_request: , push: }", "pull_request", "new.yaml", "run light", "${{ matrix.image }} image"},
		"... that no changed path starts":     {"{pull_request: {paths: [x]}}", "pull_request", "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			by := listOf(t, c.event, c.any, map[string]string{"new.yaml": "on: " + c.on + "\n" + named, "release-night-end.yaml": other})
			if s := by["release-night-end.yaml end"]; s.Decision != "run" || s.Mode != "light" {
				t.Errorf("the other workflow: %+v", s)
			}
			a, b := by["new.yaml a"], by["new.yaml b"]
			if c.want == "" {
				if by["new.yaml -"].Decision != "skip" {
					t.Errorf("new.yaml: %+v", by)
				}
				return
			}
			if got := a.Decision + " " + a.Mode; got != c.want || a.Name != c.wantName || b.Decision+" "+b.Mode != c.want || b.Name != "b" {
				t.Errorf("new.yaml: %+v and %+v, want %s %q", a, b, c.want, c.wantName)
			}
		})
	}
}

// The round of a refused workflow is red and says why; the other checks are queued as ever.
func TestTheRoundOfARefusedWorkflowIsRedAndSaysWhy(t *testing.T) {
	work, p := t.TempDir(), &page{}
	run := runIn(t, work, time.Now())
	refusedJobs := []selection{
		{Decision: "run", File: "new.yaml", JobID: "a", Mode: "light", Name: "refused: new.yaml a", MatrixKeys: "-", Needs: "-"},
		{Decision: "run", File: "new.yaml", JobID: "b", Mode: "host", Name: "b", MatrixKeys: "-", Needs: "-"},
	}
	refuse(refusedJobs, "job a needs another name")
	var b strings.Builder
	if err := writeSelection(&b, append(refusedJobs, selection{Decision: "run", File: "c.yaml", JobID: "c", Mode: "light", Name: "c", MatrixKeys: "-", Needs: "-", Reason: "x"}), true); err != nil {
		t.Fatal(err)
	}
	all := filepath.Join(run, "selection-all.tsv")
	write(t, all, b.String(), 0)
	write(t, filepath.Join(run, "selection.tsv"), b.String(), 0)
	write(t, filepath.Join(run, "event.json"), "{}", 0)
	token, before := p.poster(t).tokenFile, http.DefaultTransport
	http.DefaultTransport = throughPage{p}
	t.Cleanup(func() { http.DefaultTransport = before })
	if err := runQueue([]string{"-select", filepath.Join(run, "selection.tsv"), "-logdir", work, "-sha", "sha", "-repo", "o/r", "-token-file", token}); err != nil {
		t.Fatal(err)
	}
	at := map[string]commitStatus{}
	for _, s := range p.at {
		at[s.Context] = s
	}
	for _, c := range []string{"refused: new.yaml a", "b"} {
		if s := at[c]; s.State != "error" || !strings.Contains(s.Description, "job a needs another name") {
			t.Errorf("%s: %+v", c, s)
		}
	}
	if at["c"].State != "pending" {
		t.Errorf("c: %+v", at["c"])
	}
	if s, d := judgeOf(all, "ci-gate", 0)(p.at); s != "failure" || !strings.Contains(d, "refused: new.yaml a") {
		t.Errorf("the gate says %s: %s", s, d)
	}
	// Nothing starts it: run-pr.sh takes the light and the host workflows by their mode.
	sh := slurp(t, "../run-pr.sh")
	for _, mode := range []string{"host", "light"} {
		if !strings.Contains(sh, `awk -F'\t' '$4 == "`+mode+`" {print $2}' "$run/selection.tsv"`) {
			t.Errorf("run-pr.sh takes the %s workflows in another way", mode)
		}
	}
}
