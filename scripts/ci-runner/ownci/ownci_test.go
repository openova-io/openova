package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"platform/**", "platform/gitea/chart/values.yaml", true},
		{"platform/*", "platform/gitea/chart/values.yaml", false},
		{"platform/*/chart/**", "platform/gitea/chart/values.yaml", true},
		{"**/go.mod", "go.mod", true},
		{"**/go.mod", "core/controllers/go.mod", true},
		{"**/go.mod", "core/controllers/go.sum", false},
		{"*.md", "README.md", true},
		{"*.md", "docs/README.md", false},
		{"docs/**/*.md", "docs/a/b/c.md", true},
		{"docs/**/*.md", "docs/c.md", true},
		{".github/workflows/x.yaml", ".github/workflows/x.yaml", true},
		{".github/workflows/x.yaml", ".github/workflows/xxyaml", false},
		{"scripts/check-[a-c]*.sh", "scripts/check-b.sh", true},
		{"scripts/check-[a-c]*.sh", "scripts/check-z.sh", false},
		{"a?b", "ab", true},
		{"a?b", "b", true},
		{"a?b", "aab", false},
		{"a+b", "aaab", true},
		{"a+b", "b", false},
	}
	for _, c := range cases {
		if got := globMatch(c.pattern, c.path); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v (regexp %s)", c.pattern, c.path, got, c.want, globRegexp(c.pattern))
		}
	}
}

func TestMatchListNegation(t *testing.T) {
	pats := []string{"docs/**", "!docs/ledger/**", "docs/ledger/keep.md"}
	for path, want := range map[string]bool{
		"docs/a.md":           true,
		"docs/ledger/x.md":    false,
		"docs/ledger/keep.md": true,
		"core/x.go":           false,
	} {
		if got := matchList(pats, path); got != want {
			t.Errorf("matchList(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestContextName(t *testing.T) {
	m := map[string]any{"module": "core/services/auth", "n": float64(1)}
	if got := contextName("go test — ${{ matrix.module }}", []string{"module", "n"}, m); got != "go test — core/services/auth" {
		t.Errorf("got %q", got)
	}
	if got := contextName("u", []string{"n", "module"}, m); got != "u (1, core/services/auth)" {
		t.Errorf("got %q", got)
	}
	if got := contextName("scope", nil, nil); got != "scope" {
		t.Errorf("got %q", got)
	}
}

const wfPaths = `{"name":"x","on":{"pull_request":{"paths":["platform/**","!platform/x/**"]},"push":{"branches":["main"]}},
"permissions":{"contents":"read"},
"jobs":{"b":{"runs-on":"ubuntu-latest","needs":"a"},"a":{"name":"job ${{ matrix.p }}","runs-on":"ubuntu-latest","strategy":{"matrix":{"p":[1],"include":[]}}}}}`

func TestSelectWorkflow(t *testing.T) {
	got, err := selectWorkflow("x.yaml", []byte(wfPaths), []string{"platform/gitea/a"}, "main", "synchronize", map[string]bool{"x.yaml a": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].JobID != "b" || got[1].JobID != "a" {
		t.Fatalf("jobs in file order b, a: %+v", got)
	}
	if got[0].Needs != "a" || got[1].Mode != "host" || got[1].MatrixKeys != "p" || got[0].Mode != "light" {
		t.Errorf("fields: %+v", got)
	}
	got, _ = selectWorkflow("x.yaml", []byte(wfPaths), []string{"platform/x/a", "docs/a"}, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a negated path must not select: %+v", got)
	}
	write := strings.Replace(wfPaths, `"contents":"read"`, `"packages":"write"`, 1)
	got, _ = selectWorkflow("x.yaml", []byte(write), []string{"platform/gitea/a"}, "main", "synchronize", nil)
	if len(got) != 2 || got[0].Decision != "run" || !strings.Contains(got[0].Reason, "asks to write packages") {
		t.Errorf("a writing workflow runs, as on a pull request, and its reason names the writes: %+v", got)
	}
	got, _ = selectWorkflow("p.yaml", []byte(`{"on":{"push":null},"jobs":{"a":{}}}`), nil, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("no pull_request trigger must not run: %+v", got)
	}
	got, _ = selectWorkflow("t.yaml", []byte(`{"on":{"pull_request":{"types":["opened"]}},"jobs":{"a":{}}}`), nil, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a type filter must apply: %+v", got)
	}
	got, _ = selectWorkflow("i.yaml", []byte(`{"on":{"pull_request":{"paths-ignore":["docs/**"]}},"jobs":{"a":{}}}`), []string{"docs/a.md"}, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("paths-ignore of every path must skip: %+v", got)
	}
}

func TestGateVerdict(t *testing.T) {
	ok := commitStatus{Context: "a", State: "success"}
	cases := []struct {
		all  []commitStatus
		want string
	}{
		{nil, "failure"},
		{[]commitStatus{{Context: "ci-gate", State: "success"}}, "failure"},
		{[]commitStatus{ok, {Context: "ci-gate", State: "failure"}}, "success"},
		{[]commitStatus{ok, {Context: "b", State: "pending"}}, "pending"},
		{[]commitStatus{ok, {Context: "b", State: "pending"}, {Context: "c", State: "error"}}, "failure"},
		{[]commitStatus{ok, {Context: "c", State: "failure"}}, "failure"},
	}
	for i, c := range cases {
		if got, desc := gateVerdict("ci-gate", c.all); got != c.want {
			t.Errorf("case %d: %s (%s), want %s", i, got, desc, c.want)
		}
	}
	if _, desc := gateVerdict("ci-gate", []commitStatus{ok, {Context: "red one", State: "failure"}}); !strings.Contains(desc, "red one") {
		t.Errorf("the description names the red status: %s", desc)
	}
}

func TestSelectPush(t *testing.T) {
	defer func() { eventName = "pull_request" }()
	eventName = "push"
	wf := `{"on":{"push":{"branches":["main"],"paths":["platform/*/chart/**"]},"pull_request":null},"jobs":{"a":{}}}`
	got, _ := selectWorkflow("r.yaml", []byte(wf), []string{"platform/flux/chart/values.yaml"}, "main", "", nil)
	if len(got) != 1 || got[0].Decision != "run" {
		t.Errorf("a push to main that changes a chart must select: %+v", got)
	}
	got, _ = selectWorkflow("r.yaml", []byte(wf), []string{"platform/flux/chart/values.yaml"}, "wp/x", "", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a push to another branch must not select: %+v", got)
	}
	got, _ = selectWorkflow("t.yaml", []byte(`{"on":{"push":{"tags":["v*"]}},"jobs":{"a":{}}}`), nil, "main", "", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a tags-only push filter must not select a branch: %+v", got)
	}
	got, _ = selectWorkflow("p.yaml", []byte(`{"on":{"pull_request":null},"jobs":{"a":{}}}`), nil, "main", "", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a workflow without a push trigger must not select on a push: %+v", got)
	}
}

func TestReadLimits(t *testing.T) {
	d := t.TempDir()
	p := d + "/t.txt"
	if err := os.WriteFile(p, []byte("build 30\ncheck ${{ inputs.t }}\nlint \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &watcher{limits: readLimits(p)}
	if w.limit("build") != 30*time.Minute || w.limit("check") != defaultLimit || w.limit("lint") != defaultLimit || w.limit("absent") != defaultLimit {
		t.Errorf("limits: %v", w.limits)
	}
}

func TestGateWithoutInstall(t *testing.T) {
	all := []commitStatus{{Context: "lint", State: "success"}, {Context: "conformance-local", State: "failure"}}
	st, d := gateVerdictWithout("ci-gate", all, map[string]bool{"conformance-local": true})
	if st != "success" || !strings.Contains(d, "conformance-local failure") {
		t.Errorf("an install that failed must not fail the gate, and be named: %s %s", st, d)
	}
	st, _ = gateVerdictWithout("ci-gate", []commitStatus{{Context: "lint", State: "pending"}, {Context: "conformance-local", State: "success"}}, map[string]bool{"conformance-local": true})
	if st != "pending" {
		t.Errorf("a light job still running keeps the gate pending: %s", st)
	}
}

func TestOutcomeOfSkippedNeeds(t *testing.T) {
	w := &watcher{jobs: map[string]*selJob{
		"candidate": {ID: "candidate"},
		"gate":      {ID: "gate", Needs: []string{"candidate"}},
		"report":    {ID: "report", Needs: []string{"gate"}},
		"build":     {ID: "build"},
		"after":     {ID: "after", Needs: []string{"build"}},
		"lone":      {ID: "lone"},
	}}
	done := map[string]string{"build": "failure", "candidate": "skipped"}
	seen := map[string]bool{"build": true, "candidate": true}
	if o := w.outcome("gate", done, seen, map[string]bool{}, 0); o != "skipped" {
		t.Errorf("a job whose needed job act skipped is skipped, got %s", o)
	}
	if o := w.outcome("report", done, seen, map[string]bool{}, 0); o != "skipped" {
		t.Errorf("skipped in turn, got %s", o)
	}
	if o := w.outcome("report", done, seen, map[string]bool{}, 1); o != "unknown" {
		t.Errorf("after an act exit other than 0 a job without its own line is unknown, got %s", o)
	}
	if o := w.outcome("after", done, seen, map[string]bool{}, 0); o != "failure" {
		t.Errorf("a job whose needed job failed is a failure, got %s", o)
	}
	if o := w.outcome("lone", done, seen, map[string]bool{}, 0); o != "unknown" {
		t.Errorf("a job act neither started nor skipped is unknown, got %s", o)
	}
}

func TestSetupStep(t *testing.T) {
	for _, st := range []string{"actions/checkout@v4", "Post Set up kind", "Set up Node", "Install OpenTofu", "azure/setup-helm@v4", "variables-documents | set up Go", "fetch helm/kind-action@v1"} {
		if !setupStep(st) {
			t.Errorf("%q is a setup step", st)
		}
	}
	for _, st := range []string{"", "Run chart integration tests", "go test ./...", "Guard: no NodePort"} {
		if setupStep(st) {
			t.Errorf("%q is not a setup step", st)
		}
	}
}

func TestCreateAttempt(t *testing.T) {
	d := t.TempDir()
	for want := 1; want <= 3; want++ {
		f, p, err := createAttempt(d, "job", "", ".log")
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if filepath.Base(p) != fmt.Sprintf("job.%d.log", want) {
			t.Errorf("attempt %d: %s", want, p)
		}
		if l, _ := os.Readlink(filepath.Join(d, "job.log")); l != filepath.Base(p) {
			t.Errorf("the link names %q, not the newest %s", l, p)
		}
	}
}

func TestDiskFullIsNoFailure(t *testing.T) {
	run := func(free float64) (*watcher, string) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "state"), 0o750); err != nil {
			t.Fatal(err)
		}
		w := &watcher{p: newPoster("o/r", "sha", "", true), logdir: dir, results: filepath.Join(dir, "results.tsv"), workflow: "a.yaml", runner: "r",
			jobs: map[string]*selJob{}, entries: map[string]*entry{}, attempt: 2, minFree: 5, free: func() float64 { return free }}
		w.complete(&entry{job: &selJob{ID: "j", Name: "j"}, context: "j", start: time.Now()}, "failure", "")
		m, _ := filepath.Glob(filepath.Join(dir, "state", "j@*"))
		if len(m) != 1 {
			t.Fatalf("state files %v", m)
		}
		b, _ := os.ReadFile(m[0])
		return w, string(b)
	}
	w, st := run(2)
	if len(w.diskFull) != 1 || !strings.HasPrefix(st, "error\trunner disk full") {
		t.Errorf("2 GB free: diskFull %v, status %q", w.diskFull, st)
	}
	// The full-disk error is this try's terminal state: its line is written, error.
	if rs, _ := latestResults(w.results); len(rs) != 1 || rs[0].State != "error" {
		t.Errorf("2 GB free: results %v, want the line error", rs)
	}
	if err := w.finish(1, ""); !errors.Is(err, errDiskFull) {
		t.Errorf("2 GB free: finish %v", err)
	}
	w, st = run(50)
	if len(w.diskFull) != 0 || !strings.HasPrefix(st, "failure\t") {
		t.Errorf("50 GB free: diskFull %v, status %q", w.diskFull, st)
	}
}
