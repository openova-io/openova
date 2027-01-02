package planissue

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// host is a stand-in for the issues of the repository.
type host struct {
	issues   []Issue
	comments map[int][]string
	readers  []string // who has no write access
	deaf     bool     // SetTitle fails, as for a run that is cut after its push
}

func (h *host) OpenIssues() ([]Issue, error)      { return slices.Clone(h.issues), nil }
func (h *host) MayWrite(who string) (bool, error) { return !slices.Contains(h.readers, who), nil }
func (h *host) Comments(n int) ([]string, error)  { return h.comments[n], nil }

func (h *host) Comment(n int, text string) error {
	if h.comments == nil {
		h.comments = map[int][]string{}
	}
	h.comments[n] = append(h.comments[n], text)
	return nil
}

func (h *host) SetTitle(n int, title string) error {
	if h.deaf {
		return fmt.Errorf("issue #%d: no answer", n)
	}
	for i := range h.issues {
		if h.issues[i].Number == n {
			h.issues[i].Title = title
		}
	}
	return nil
}

func (h *host) title(n int) string {
	for _, i := range h.issues {
		if i.Number == n {
			return i.Title
		}
	}
	return ""
}

func form(title, size, waits, delivers string) string {
	return "## Title\r\n\r\n<!-- a hint -->\r\n" + title + "\r\n\r\n## Size\r\n" + size + "\r\n\r\n## Waits for\r\n" + waits + "\r\n\r\n## Delivers\r\n" + delivers + "\r\n"
}

func issue(n int, body string) Issue {
	return Issue{Number: n, Title: "as it was opened", Body: body, Author: "writer"}
}

// checkout is one clone of the scratch remote.
type checkout struct {
	t   *testing.T
	dir string
}

func (c checkout) try(name string, args ...string) (string, int) {
	c.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = c.dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		c.t.Fatalf("%s: %v", name, err)
	}
	return out.String(), cmd.ProcessState.ExitCode()
}

func (c checkout) must(name string, args ...string) string {
	c.t.Helper()
	out, code := c.try(name, args...)
	if code != 0 {
		c.t.Fatalf("%s %v: exit %d\n%s", name, args, code, out)
	}
	return out
}

func (c checkout) write(path, text string) {
	c.t.Helper()
	full := filepath.Join(c.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c checkout) read(path string) string {
	c.t.Helper()
	text, err := os.ReadFile(filepath.Join(c.dir, path)) // #nosec G304 -- a file of this repository or of the scratch checkout
	if err != nil {
		c.t.Fatal(err)
	}
	return string(text)
}

// commit puts the files on main of the remote.
func (c checkout) commit(message string, files map[string]string) {
	c.t.Helper()
	c.pull()
	for path, text := range files {
		c.write(path, text)
	}
	c.must("git", "add", ".")
	c.must("git", "commit", "--quiet", "--allow-empty", "-m", message)
	c.must("git", "push", "--quiet", "origin", "HEAD:refs/heads/main")
	c.must("git", "fetch", "--quiet", "origin")
}

func (c checkout) pull() {
	c.t.Helper()
	c.must("git", "pull", "--quiet", "--ff-only", "origin", "main")
}

// reason is what the program finds wrong with the only issue of the host. It is told to nobody.
func (c checkout) reason(h *host) string {
	c.t.Helper()
	_, faults, err := c.program(h).makeRows(h.issues)
	if err != nil {
		c.t.Fatal(err)
	}
	return strings.Join(faults[h.issues[0].Number], "\n")
}

// rows brings the checkout to main and returns the rows made from issues, by identifier.
func (c checkout) rows() map[string]string {
	c.t.Helper()
	c.pull()
	files, err := filepath.Glob(filepath.Join(c.dir, rowsDir, "*"))
	if err != nil {
		c.t.Fatal(err)
	}
	rows := map[string]string{}
	for _, f := range files {
		rows[strings.TrimSuffix(filepath.Base(f), ".yaml")] = c.read(rowsDir + "/" + filepath.Base(f))
	}
	return rows
}

func (c checkout) ids() string {
	c.t.Helper()
	var ids []string
	for id := range c.rows() {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return strings.Join(ids, " ")
}

func (c checkout) validate() (string, int) {
	c.t.Helper()
	return c.try("python3", "scripts/plan.py", "validate", "--no-fetch")
}

func (c checkout) program(h Host) Program { return Program{Dir: c.dir, Host: h, Log: io.Discard} }

func (c checkout) run(h Host) {
	c.t.Helper()
	if err := c.program(h).Run(); err != nil {
		c.t.Fatal(err)
	}
}

const smallPlan = `schema: openova.io/plan/v1
lanes: [GATE, RAILS]
resources: []
limits: {executors: 9, open_prs: 9, in_progress_per_lane: 9, spikes: 9}
budgets: {XS: {files: 5, lines: 150}, S: {files: 15, lines: 600}, M: {files: 60, lines: 3000}}
locks: []
bootstrap: []
adr_next: 1
epics: []
packages:
`

func standing(id, dropped string) string {
	return strings.NewReplacer("title: \"t\"", "title: \"a standing row\"", "dropped: false", "dropped: "+dropped).Replace(
		"- " + strings.ReplaceAll(strings.SplitN(task{issue: 1, area: "FND", title: "t", size: "S", delivers: "d"}.row(id, "RAILS"), "\n", 3)[2], "\n", "\n  "))
}

func own(t *testing.T, path string) string {
	t.Helper()
	return checkout{t, filepath.Join("..", "..", "..", "..")}.read(path)
}

// remote2 makes a scratch remote with the files on main, and returns two clones of it.
func remote2(t *testing.T, files map[string]string) (checkout, checkout) {
	t.Helper()
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t.invalid",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t.invalid", "PYTHONDONTWRITEBYTECODE": "1", "PARTNER_REDACT_REGEX": "zebra-?corp|\\bquagga\\b"} {
		t.Setenv(k, v)
	}
	root := checkout{t, t.TempDir()}
	root.must("git", "init", "--quiet", "--bare", "--initial-branch=main", "bare")
	root.must("git", "init", "--quiet", "--initial-branch=main", "a")
	a := checkout{t, filepath.Join(root.dir, "a")}
	for path, text := range files {
		a.write(path, text)
	}
	a.must("git", "remote", "add", "origin", "../bare")
	a.must("git", "add", ".")
	a.must("git", "commit", "--quiet", "-m", "the start")
	a.must("git", "push", "--quiet", "origin", "main")
	a.must("git", "fetch", "--quiet", "origin")
	root.must("git", "clone", "--quiet", "bare", "b")
	return a, checkout{t, filepath.Join(root.dir, "b")}
}

func small(t *testing.T) (checkout, checkout) {
	t.Helper()
	return remote2(t, map[string]string{
		planFile:                    smallPlan + strings.TrimRight(standing("FND-600", "false"), " ") + strings.TrimRight(standing("FND-602", "true"), " "),
		"docs/ledger/gates.yaml":    "checks: []\n",
		"scripts/plan.py":           own(t, "scripts/plan.py"),
		"scripts/ticket-lint.py":    own(t, "scripts/ticket-lint.py"),
		"docs/ledger/plan/.gitkeep": "",
	})
}

func TestTwoIssuesAtTheSameTimeGetTwoIDs(t *testing.T) {
	a, b := small(t)
	one := &host{issues: []Issue{issue(11, form("FND: One", "S", "nothing", "One."))}}
	two := &host{issues: []Issue{issue(12, form("FND: Two", "XS", "nothing", "Two."))}}
	p, raced := a.program(one), 0
	p.beforePush = func() { // the second run comes between the reading and the push of the first
		if raced++; raced == 1 {
			b.run(two)
		}
	}
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
	if raced != 2 {
		t.Fatalf("the first run pushed %d times, want 2: refused, then worked out again", raced)
	}
	if got := a.ids(); got != "FND-601 FND-603" {
		t.Fatalf("rows %q, want FND-601 FND-603: 600 and 602 stand in the plan, the second is dropped", got)
	}
	if one.title(11) != "FND-603 One" || two.title(12) != "FND-601 Two" {
		t.Errorf("titles %q and %q", one.title(11), two.title(12))
	}
	if out, code := a.validate(); code != 0 || out != "" {
		t.Errorf("validate: exit %d\n%s", code, out)
	}

	// Two issues in one run, and two runs with one and the same issue.
	both := &host{issues: []Issue{issue(14, form("FND: Four", "S", "FND-601, FND-600", "Four.")), issue(13, form("FND: Three", "M", "nothing", "Three."))}}
	p, raced = a.program(both), 0
	p.beforePush = func() {
		if raced++; raced == 1 {
			b.run(both)
		}
	}
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
	if got := a.ids(); got != "FND-601 FND-603 FND-604 FND-605" || both.title(13) != "FND-604 Three" || both.title(14) != "FND-605 Four" {
		t.Errorf("rows %q, titles %q and %q", got, both.title(13), both.title(14))
	}
	if row := a.rows()["FND-605"]; !strings.Contains(row, "\nissue: 14\n") || !strings.Contains(row, "\ndepends_on: [FND-601, FND-600]\n") || !strings.Contains(row, "\nlane: RAILS\n") {
		t.Errorf("the row of the fourth issue:\n%s", row)
	}
}

func TestARepeatedRunMakesNoSecondRow(t *testing.T) {
	a, b := small(t)
	h := &host{deaf: true, issues: []Issue{issue(11, form("FND: One", "S", "nothing", "One."))}}
	if err := a.program(h).Run(); err == nil {
		t.Fatal("a title that could not be written is no success")
	}
	h.deaf = false // the first run was cut after its push: the next one finishes it, from another checkout
	b.run(h)
	head := a.must("git", "ls-remote", "origin", "main")
	a.run(h)
	if a.ids() != "FND-601" || h.title(11) != "FND-601 One" || a.must("git", "ls-remote", "origin", "main") != head {
		t.Errorf("rows %q, title %q; the third run must change nothing", a.ids(), h.title(11))
	}

	// A number is never given again: not one that a merge names before its row is there, and not one whose row is gone.
	a.commit("fix: early\n\nRepair-Task: FND-603", nil)
	a.must("git", "rm", "--quiet", rowsDir+"/FND-601.yaml")
	a.commit("fix: a row is lost", nil)
	h.issues = []Issue{issue(12, form("FND: Two", "S", "nothing", "Two."))}
	a.run(h)
	if a.ids() != "FND-604" {
		t.Errorf("rows %q, want FND-604", a.ids())
	}

	// The merge that names the row books it.
	a.commit("fix: two\n\nRepair-Task: FND-604", nil)
	if out := a.must("python3", "scripts/plan.py", "booked", "--no-fetch"); !strings.Contains(out, "\nFND-604 ") {
		t.Errorf("booked: %s", out)
	}
}

func TestAFaultyIssueIsAnsweredAndMakesNoRow(t *testing.T) {
	a, _ := small(t)
	installation := "\x68w307"
	for name, c := range map[string]struct{ body, want string }{
		"a heading is missing":     {"## Title\nFND: x\n## Delivers\nx\n", "`## Size` is missing"},
		"a heading stands twice":   {form("FND: x", "S", "nothing", "x") + "## Size\nM\n", "`## Size` stands more than once"},
		"only the hint":            {form("", "S", "nothing", "x"), "Nothing stands below `## Title`"},
		"no area":                  {form("A title", "S", "nothing", "x"), "three letters of its area"},
		"an unknown area":          {form("XYZ: x", "S", "nothing", "x"), "`XYZ` is not an area"},
		"a size that is not one":   {form("FND: x", "L", "nothing", "x"), "The size must be"},
		"an unknown task":          {form("FND: x", "S", "FND-999", "x"), "`FND-999`, which is not in the plan"},
		"a dropped task":           {form("FND: x", "S", "FND-602", "x"), "`FND-602`, which is dropped"},
		"no identifier":            {form("FND: x", "S", "@somebody", "x"), "the word `nothing` or identifiers"},
		"a very long title":        {form("FND: "+strings.Repeat("x", maxTitle+1), "S", "nothing", "x"), "longer than"},
		"a very long text":         {form("FND: x", "S", "nothing", strings.Repeat("x", maxDelivers+1)), "longer than"},
		"a control character":      {form("FND: x\x1b[2J", "S", "nothing", "x"), "cannot be printed"},
		"the name of installation": {form("FND: x", "S", "nothing", "seen on "+installation), "names an installation"},
	} {
		h := &host{issues: []Issue{issue(21, c.body)}}
		if got := a.reason(h); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for %q, want %q", name, got, c.want)
		}
		a.run(h)
		a.run(h)
		if len(h.comments[21]) != 1 || h.title(21) != "as it was opened" {
			t.Errorf("%s: title %q, answers %q; want one", name, h.title(21), h.comments[21])
		}
		for _, text := range h.comments[21] {
			if strings.Contains(text, "@") || strings.Contains(text, installation) {
				t.Errorf("%s: the answer repeats a text of the issue: %s", name, text)
			}
		}
	}
	if a.ids() != "" {
		t.Fatalf("rows %q, want none", a.ids())
	}

	// A faulty issue does not hold back another one; corrected, it gets its row; another fault gets no second answer.
	h := &host{readers: []string{"visitor"}, issues: []Issue{
		issue(22, form("FND: x", "L", "nothing", "x")), issue(23, form("FND: Good", "S", "nothing", "x")),
		{Number: 24, Title: "from outside", Body: form("FND: x", "S", "nothing", "x"), Author: "visitor"},
		{Number: 25, Title: "no task", Body: "## Title\nA report", Author: "writer"},
	}}
	a.run(h)
	h.issues[0].Body = form("FND: x", "S", "FND-998", "x")
	a.run(h)
	h.issues[0].Body = form("FND: Corrected", "S", "FND-601", "x")
	a.run(h)
	if a.ids() != "FND-601 FND-603" || len(h.comments[22]) != 1 || h.title(22) != "FND-603 Corrected" {
		t.Errorf("rows %q, title %q, answers %q", a.ids(), h.title(22), h.comments[22])
	}
	if h.title(24) != "from outside" || h.title(25) != "no task" || len(h.comments) != 1 {
		t.Errorf("an issue of a visitor and one without the form are left alone: %q %q %q", h.title(24), h.title(25), h.comments)
	}
}

// A row goes to main without a round, so what redact-guard.yml and no-decision-numbers refuse is refused here.
func TestAConfidentialWordMakesNoRow(t *testing.T) {
	a, _ := small(t)
	const decision = "rul" + "ing" // in two parts, so that this file holds no mention
	start := a.must("git", "ls-remote", "origin", "main")
	for name, c := range map[string]struct{ title, delivers, word, want string }{
		"a decision in the text":          {"x", "By the " + decision + "\r\n 147 it is so.", "147", "below `## Delivers` cites a decision by its number"},
		"a decision in the title":         {"As R" + decision[1:] + "s #12 says", "x", "#12", "below `## Title` cites a decision by its number"},
		"a partner in the text":           {"x", "Seen at ZebraCorp.", "ebra", "below `## Delivers` holds a name that this public repository may not say"},
		"a partner in the title":          {"zebra-corp wants it", "x", "ebra", "below `## Title` holds a name"},
		"a partner at an edge, as a word": {"x", "Quagga", "uagga", "below `## Delivers` holds a name"},
	} {
		h := &host{issues: []Issue{issue(21, form("FND: "+c.title, "S", "nothing", c.delivers))}}
		var log strings.Builder
		p := a.program(h)
		p.Log = &log
		for range 2 {
			if err := p.Run(); err != nil {
				t.Fatal(err)
			}
		}
		if len(h.comments[21]) != 1 || h.title(21) != "as it was opened" {
			t.Errorf("%s: title %q, answers %q; want one", name, h.title(21), h.comments[21])
		}
		if got := a.reason(h); !strings.Contains(got, c.want) || strings.Contains(got, c.word) {
			t.Errorf("%s: refused for %q, want %q", name, got, c.want)
		}
		if said := strings.Join(h.comments[21], "") + log.String(); strings.Contains(said, c.word) {
			t.Errorf("%s: the answer or the log repeats the word: %s", name, said)
		}
	}
	if a.must("git", "ls-remote", "origin", "main") != start {
		t.Fatalf("main moved, rows %q", a.ids())
	}

	// The refused one takes no number from the next one, and the ordinary words pass.
	a.run(&host{issues: []Issue{issue(21, form("FND: x", "S", "nothing", "zebracorp")), issue(22, form("FND: Good", "S", "nothing", "An over"+decision+" 3, a zebra, quaggas."))}})
	if a.ids() != "FND-601" || !strings.Contains(a.rows()["FND-601"], "\nissue: 22\n") {
		t.Errorf("rows %q, want FND-601 from issue 22", a.rows())
	}
}

// Whoever reads the issue or the log of the run learns that there is no row, and not why.
func TestEveryRefusalSaysTheSame(t *testing.T) {
	a, _ := small(t)
	first, from := "", ""
	for _, c := range []struct{ name, body string }{
		{"a malformed form", "## Title\nFND: x\n## Delivers\nx\n"},
		{"a size that is none", form("FND: x", "L", "nothing", "x")},
		{"an unknown task", form("FND: x", "S", "FND-999", "x")},
		{"a partner", form("FND: x", "S", "nothing", "Seen at ZebraCorp.")},
		{"a partner in the title", form("FND: zebra-corp", "S", "nothing", "x")},
		{"a decision", form("FND: x", "S", "nothing", "By rul"+"ing 147.")},
		{"an installation", form("FND: x", "S", "nothing", "seen on \x68w307")},
	} {
		h := &host{issues: []Issue{issue(21, c.body)}}
		var log strings.Builder
		p := a.program(h)
		p.Log = &log
		if err := p.Run(); err != nil {
			t.Fatal(err)
		}
		said := strings.Join(h.comments[21], "\n--\n") + "\nlog: " + log.String()
		if len(h.comments[21]) != 1 {
			t.Errorf("%s: %d answers, want one", c.name, len(h.comments[21]))
		}
		if first == "" {
			first, from = said, c.name
		}
		if said != first {
			t.Errorf("%s is told apart from %s:\n%s\n%s", c.name, from, said, first)
		}
	}
	for _, hint := range []string{"confidential", "partner", "public", "name", "decision", "word", "secret"} {
		if strings.Contains(strings.ToLower(first), hint) {
			t.Errorf("the answer or the log says %q: %s", hint, first)
		}
	}
}

func TestWithoutTheNamesNothingRuns(t *testing.T) {
	a, _ := small(t)
	start := a.must("git", "ls-remote", "origin", "main")
	for names, want := range map[string]string{"": "PARTNER_REDACT_REGEX is not set", " \n": "PARTNER_REDACT_REGEX is not set", "zebra(": "PARTNER_REDACT_REGEX failed"} {
		t.Setenv("PARTNER_REDACT_REGEX", names)
		h := &host{issues: []Issue{issue(11, form("FND: One", "S", "nothing", "One.")), issue(12, form("FND: x", "L", "nothing", "x"))}}
		err := a.program(h).Run()
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "zebra") {
			t.Errorf("%q: error %v, want one with %q and without the names", names, err, want)
		}
		if h.title(11) != "as it was opened" || len(h.comments) != 0 || a.must("git", "ls-remote", "origin", "main") != start {
			t.Errorf("%q: something was written: title %q, answers %q", names, h.title(11), h.comments)
		}
	}
}

func TestRows(t *testing.T) {
	const file = "epics:\n- id: FND-001\n  title: no task\npackages:\n- id: FND-002\n  title: a\n  touches:\n  - a: b\n    dropped: true\n# a remark\n  dropped: false\n- id: CTL-S1\n  size: S\nlater:\n- id: FND-003\n"
	line := func(id, text string) string { return "0a1b:" + rowsDir + "/" + id + ".yaml:" + text + "\n" }
	rows, err := Rows(file, line("FND-004", "id: FND-004")+line("FND-004", "delivers: \"a: b\""))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows["FND-002"]["dropped"] != "false" || rows["CTL-S1"]["size"] != "S" || rows["FND-004"]["delivers"] != "\"a: b\"" {
		t.Errorf("rows %q", rows)
	}
	for name, c := range map[string][2]string{
		"no list":             {"epics:\n", ""},
		"twice in the file":   {file[:len(file)-len("later:\n- id: FND-003\n")] + "- id: FND-002\n", ""},
		"in both places":      {file, line("FND-002", "id: FND-002")},
		"the id of another":   {file, line("FND-004", "id: FND-005")},
		"no id":               {file, line("FND-004", "title: a")},
		"a name that is none": {file, line("notes", "id: FND-004")},
	} {
		if rows, err := Rows(c[0], c[1]); err == nil {
			t.Errorf("%s: no error, rows %q", name, rows)
		}
	}
}

func TestStandingRowsKeepIDPointsAndState(t *testing.T) {
	files := map[string]string{"scripts/plan.py": own(t, "scripts/plan.py")}
	for _, f := range []string{planFile, "docs/ledger/gates.yaml", "docs/ledger/plan/unbooked.yaml"} {
		files[f] = own(t, f)
	}
	done, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "docs/ledger/plan/done/*.yaml"))
	if err != nil || len(done) == 0 {
		t.Fatalf("no done markers: %v", err)
	}
	for _, f := range done {
		p := "docs/ledger/plan/done/" + filepath.Base(f)
		files[p] = own(t, p)
	}
	a, _ := remote2(t, files)
	a.commit("fix: a repair\n\nRepair-Task: FND-672", nil)
	state := func() []string {
		return strings.Split(a.must("python3", "scripts/plan.py", "state", "--no-fetch"), "\n")
	}
	was := state()
	const hostile = "\"Quoted\": a # title, it's `{a: b}` <&> - [x] \\n é."
	h := &host{issues: []Issue{issue(31, form("FND: "+hostile, "M", "FND-668", hostile))}}
	a.run(h)
	rows := a.rows()
	if len(rows) != 1 {
		t.Fatalf("rows %v, want one", rows)
	}
	if a.read(planFile) != files[planFile] {
		t.Error("the plan file changed")
	}
	var id string
	for id = range rows {
		if strings.Contains(files[planFile], "\n- id: "+id+"\n") {
			t.Errorf("%s stands in the plan file already", id)
		}
	}
	is := slices.DeleteFunc(state(), func(l string) bool { return strings.HasPrefix(l, id+" ") })
	if len(was) < 100 || !reflect.DeepEqual(is, was) {
		t.Errorf("the states of the %d standing rows changed", len(was))
	}
	a.must("python3", "scripts/plan.py", "render", "--no-fetch")
	if want := "\n| " + id + " | " + hostile + " | planned | RAILS |\n"; !strings.Contains(a.read("docs/ledger/TRACKER.md"), want) {
		t.Errorf("plan.py does not read the title back as it was written, want%s\nrow:\n%s", want, rows[id])
	}
	if !strings.Contains(rows[id], "\nsize: M\n") || !strings.HasSuffix(rows[id], "\ndelivers: "+quote(hostile)+"\n") {
		t.Errorf("the row:\n%s", rows[id])
	}
}

// plan.py judges the rows from both places by the same rules, and Check what only a row file has.
func TestThePlanToolJudgesARowFile(t *testing.T) {
	a, _ := small(t)
	a.run(&host{issues: []Issue{issue(11, form("FND: One", "S", "nothing", "One."))}})
	good := a.rows()["FND-601"]
	path := func(id string) string { return rowsDir + "/" + id + ".yaml" }
	check := func(where string) (int, string) {
		t.Helper()
		n, faults, err := Check(where)
		if err != nil {
			t.Fatal(err)
		}
		return n, strings.Join(faults, "\n")
	}
	if n, faults := check(a.dir); n != 1 || faults != "" {
		t.Errorf("Check of the one row: %d files, %s", n, faults)
	}
	if _, faults := check(filepath.Join("..", "..", "..", "..")); faults != "" {
		t.Errorf("Check of this repository: %s", faults)
	}
	for name, c := range map[string]struct{ id, text, tool, check string }{
		"an id in both places":  {"FND-600", strings.Replace(good, "id: FND-601", "id: FND-600", 1), "FND-600: id is used more than once", "FND-600 is also in " + planFile},
		"two rows of one issue": {"FND-604", strings.Replace(good, "id: FND-601", "id: FND-604", 1), "", "issue 11 has a row already"},
		"another file name":     {"FND-604", good, "FND-601: id is used more than once", "the name of the file must be the id"},
		"no issue":              {"FND-601", strings.Replace(good, "issue: 11", "issue: 0", 1), "", "one line issue:"},
		"no YAML":               {"FND-601", "a: [", "not valid YAML", "FND-601.yaml: must hold one line id:"},
		"a size that is none":   {"FND-601", strings.Replace(good, "size: S", "size: L", 1), "FND-601: size", ""},
		"an unknown field":      {"FND-601", good + "extra: 1\n", "FND-601: unknown field extra", ""},
		"dropped with a remark": {"FND-601", strings.Replace(good, "dropped: false", "dropped: true  # why", 1), "", "one line dropped:"},
		"a name that is no id":  {"notes", "x\n", "packages entry 4", "only files <ID>.yaml"},
	} {
		a.write(path(c.id), c.text)
		if out, code := a.validate(); c.tool == "" && code != 0 || c.tool != "" && (code != 1 || !strings.Contains(out, c.tool)) {
			t.Errorf("%s: validate: exit %d, want %q in\n%s", name, code, c.tool, out)
		}
		if _, faults := check(a.dir); c.check == "" && faults != "" || !strings.Contains(faults, c.check) {
			t.Errorf("%s: Check: want %q in\n%s", name, c.check, faults)
		}
		a.must("git", "clean", "--quiet", "--force", "docs")
		a.must("git", "checkout", "--quiet", "--", "docs")
	}

	// A pull request adds no row and deletes none; a plan change may correct one.
	a.write("../body", "Work-Package: PLAN\n")
	judge := func(want int, change ...string) {
		t.Helper()
		a.must("git", "checkout", "--quiet", "-B", "change", "origin/main")
		if change[0] == "rm" {
			a.must("git", "rm", "--quiet", change[1])
		} else {
			a.write(change[0], change[1])
			a.must("git", "add", ".")
		}
		a.must("git", "commit", "--quiet", "-m", "a change")
		if out, code := a.try("python3", "scripts/plan.py", "check-pr", "--base", "origin/main", "--head", "HEAD", "--body-file", "../body"); code != want || want == 1 && !strings.Contains(out, "only tools/guards/cmd/plan-issue adds a row") {
			t.Errorf("check-pr of %s: exit %d, want %d\n%s", change[0], code, want, out)
		}
	}
	judge(1, path("FND-604"), strings.NewReplacer("FND-601", "FND-604", "issue: 11", "issue: 12").Replace(good))
	judge(1, "rm", path("FND-601"))
	judge(0, path("FND-601"), strings.Replace(good, "size: S", "size: M", 1))
}

func TestGitHub(t *testing.T) {
	if _, err := NewGitHub("https://example.invalid/o/r"); err == nil {
		t.Error("another host is accepted")
	}
	g, err := NewGitHub("git@github.com:o/r.git\n")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	g.run = func(stdin []byte, args ...string) ([]byte, error) {
		sent = append(sent, strings.Join(args, " ")+" "+string(stdin))
		switch {
		case strings.Contains(args[0], "/issues?"): // two pages
			return []byte(`[{"number":1,"title":"a","body":null,"user":{"login":"w"}},{"number":2,"pull_request":{}}]` + "\n" + `[{"number":3,"body":"b","user":null}]`), nil
		case strings.Contains(args[0], "/comments?"):
			return []byte(`[{"body":"x"}][{"body":"y"}]`), nil
		case strings.Contains(args[0], "/gone/"):
			return nil, fmt.Errorf("gh: %w", errNotFound)
		case strings.Contains(args[0], "/broken/"):
			return nil, fmt.Errorf("gh: no network")
		case strings.Contains(args[0], "/permission"):
			return []byte(`{"permission":"` + strings.Split(args[0], "/")[4] + `"}`), nil
		}
		return []byte(`{}`), nil
	}
	if got, err := g.OpenIssues(); err != nil || !reflect.DeepEqual(got, []Issue{{Number: 1, Title: "a", Author: "w"}, {Number: 3, Body: "b"}}) {
		t.Errorf("issues %+v, %v", got, err)
	}
	if got, err := g.Comments(3); err != nil || strings.Join(got, "") != "xy" {
		t.Errorf("comments %q, %v", got, err)
	}
	for who, want := range map[string]bool{"admin": true, "write": true, "read": false, "none": false, "gone": false, "": false} {
		if got, err := g.MayWrite(who); err != nil || got != want {
			t.Errorf("MayWrite(%q) = %v, %v", who, got, err)
		}
	}
	if ok, err := g.MayWrite("broken"); err == nil || ok {
		t.Error("a right that cannot be read is an error, never a yes")
	}
	sent = nil
	if err := g.Comment(3, "a \"b\""); err != nil {
		t.Fatal(err)
	}
	if err := g.SetTitle(3, "t"); err != nil {
		t.Fatal(err)
	}
	if want := []string{`repos/o/r/issues/3/comments --method POST --input - {"body":"a \"b\""}`, `repos/o/r/issues/3 --method PATCH --input - {"title":"t"}`}; !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %q", sent)
	}
}
