package main

import (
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
		"no check is selected":                  {nil, 0, false},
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
		_, err = selectWorkflow("x.yaml", raw, nil, "main", "synchronize", nil)
		if (err != nil) != refused {
			t.Errorf("%q: %v, want refused %v", name, err, refused)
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
	}{
		"whole":                     {list, "", "", false, "a.yaml c.yaml"},
		"whole, one workflow named": {list, "c.yaml", "", false, "c.yaml"},
		"cut off":                   {list + "; exit 1", "", "", true, ""},
		"the copy has no room":      {list, "", `ln -s /dev/full "$run/selection.tsv"`, true, ""},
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
				c.red != strings.Contains(string(said), "-context ci-gate -state error") {
				t.Errorf("ended %v, said %q: %s", err, said, out)
			}
			if c.red {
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
