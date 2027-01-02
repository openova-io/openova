package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/planissue"
)

// planHead is a plan that scripts/plan.py reads as well formed, up to its rows. AAA-009 stands only in the list epics.
const planHead = `schema: openova.io/plan/v1
lanes: [RAILS]
resources: []
limits:
  executors: 1
  open_prs: 1
  in_progress_per_lane: 1
  spikes: 1
budgets:
  XS: {files: 5, lines: 150}
  S: {files: 15, lines: 600}
  M: {files: 60, lines: 3000}
locks: []
bootstrap: []
adr_next: 1
epics:
- id: AAA-009
  title: "An epic"
  wave: W4
  packages: [AAA-001]
packages:
`

func row(id, rev, repeatable, dropped string) string {
	return "- id: " + id + "\n  title: \"A title\"\n  area: FND\n  epic: null\n  type: fix\n  wave: W4\n  size: S\n  lane: RAILS\n" +
		"  depends_on: []\n  after: []\n  touches:\n  - core/a.go\n  resources: []\n  flips: []\n  implements: []\n  proven_by: null\n" +
		"  precondition: null\n  acceptance: []\n  rollback: revert\n  adr: null\n  due: null\n  budget:\n    files: 1\n    lines: 9\n" +
		"  repeatable: " + repeatable + "\n  ticket_rev: " + rev + "\n  dropped: " + dropped + "\n  delivers: \"A sentence: with a colon.\"\n"
}

// made is the same row as a file that cmd/plan-issue made from an issue.
func made(id, dropped string) string {
	return "# Made from issue #7.\nissue: 7\n" + strings.ReplaceAll(strings.TrimPrefix(row(id, "0", "false", dropped), "- "), "\n  ", "\n")
}

func marker(id, rev string) string {
	return "schema: openova.io/plan-done/v1\nid: " + id + "\nticket_rev: " + rev + "\n"
}

// rows are the packages of the plan on main in these tests.
var rows = row("AAA-001", "0", "false", "false") + row("AAA-002", "0", "false", "false") + row("AAA-003", "0", "false", "true") +
	row("AAA-004", "0", "true", "false") + row("AAA-005", "2", "false", "false") + row("AAA-006", "0", "false", "false") +
	row("AAA-008", "0", "false", "false") + row("AAA-010", "0", "false", "false")

// base is the tree of main in these tests.
var base = map[string]string{
	planFile:                 planHead + rows,
	doneDir + "AAA-002.yaml": marker("AAA-002", "0") + "merged_commit: 0123456789012345678901234567890123456789\n",
	doneDir + "AAA-006.yaml": marker("AAA-006", "1"), // the marker of another ticket_rev closes nothing
}

// at is a pull request against a main that holds tree, where the merge 0a1b2c3d4e5f books AAA-010.
func at(tree map[string]string, body string, changed ...string) pullRequest {
	return pullRequest{body: body, changed: changed,
		read:   func(f string) (string, bool, error) { s, ok := tree[f]; return s, ok, nil },
		rows:   func() (map[string]map[string]string, error) { return planissue.Rows(tree[planFile], "") },
		booked: func() (map[string]string, error) { return map[string]string{"AAA-010": "0a1b2c3d4e5f"}, nil },
		message: func(c string) (string, bool, error) {
			return "fix: a\n\nRepair-Task: AAA-010\nRepair-Task: AAA-005\n", strings.HasPrefix("0a1b2c3d4e5f", c), nil
		}}
}

func TestJudge(t *testing.T) {
	code := []string{"core/a.go"}
	for _, c := range []struct {
		name, body, branch, author string
		changed                    []string
		refused                    []string // a part of each reason, in order; none = passes
	}{
		{name: "an open task", body: "Repair-Task: AAA-001\n\nRefs #1\n", branch: "fix/a", changed: code},
		{name: "an open task in a body with Windows line ends", body: "Text\r\nRepair-Task: AAA-008\r\nMore\r\n", changed: code},
		{name: "two open tasks", body: "Repair-Task: AAA-001\nRepair-Task: AAA-008\n", changed: code},
		{name: "an open task that the merge will not finish", body: "Repair-Task: AAA-001\nPlan-Booking: none AAA-001\n", changed: code},
		{name: "a marker of another ticket_rev", body: "Repair-Task: AAA-006\n", changed: code},

		{name: "no line", body: "A repair.\n", branch: "fix/a", changed: code, refused: []string{"holds no line"}},
		{name: "no line on a branch with another name", branch: "docs/a", changed: code, refused: []string{"holds no line"}},
		{name: "the ID only in running text", body: "See Repair-Task: AAA-001\n", changed: code, refused: []string{"holds no line"}},
		{name: "an unknown task", body: "Repair-Task: ZZZ-999\n", changed: code, refused: []string{"ZZZ-999 is not a task"}},
		{name: "an ID outside the packages", body: "Repair-Task: AAA-009\n", changed: code, refused: []string{"AAA-009 is not a task"}},
		{name: "a task finished by its marker", body: "Repair-Task: AAA-002\n", changed: code, refused: []string{"AAA-002 is finished: its done marker"}},
		{name: "a task finished by its merge", body: "Repair-Task: AAA-010\n", changed: code, refused: []string{"AAA-010 is finished: the merge 0a1b2c3d4e5f"}},
		{name: "a dropped task", body: "Repair-Task: AAA-003\n", changed: code, refused: []string{"AAA-003 is dropped"}},
		{name: "a standing package", body: "Repair-Task: AAA-004\n", changed: code, refused: []string{"AAA-004 is a standing package"}},
		{name: "a task with a ticket", body: "Repair-Task: AAA-005\n", changed: code, refused: []string{"write the line 'Work-Package: AAA-005'"}},
		{name: "a finished task beside an open one", body: "Repair-Task: AAA-002\nRepair-Task: AAA-001\nRepair-Task: AAA-010\n", changed: code},
		{name: "two finished tasks", body: "Repair-Task: AAA-002\nRepair-Task: AAA-010\n", changed: code, refused: []string{"AAA-002 is finished", "AAA-010 is finished"}},
		{name: "a finished task that the merge will not finish", body: "Repair-Task: AAA-002\nPlan-Booking: none AAA-002\n", changed: code, refused: []string{"AAA-002 is finished"}},
		{name: "an open and a dropped task", body: "Repair-Task: AAA-001\nRepair-Task: AAA-003\n", changed: code, refused: []string{"AAA-003 is dropped"}},
		{name: "a ticketed task beside an open one", body: "Repair-Task: AAA-005\nRepair-Task: AAA-001\n", changed: code},
		{name: "a ticketed and a finished task", body: "Repair-Task: AAA-005\nRepair-Task: AAA-002\n", changed: code, refused: []string{"AAA-005 has a ticket", "AAA-002 is finished"}},
		{name: "two IDs in one line", body: "Repair-Task: AAA-001, AAA-008\n", changed: code, refused: []string{"not one ID"}},
		{name: "an empty line", body: "Repair-Task:\nAAA-001\n", changed: code, refused: []string{"not one ID"}},

		{name: "a revert opens the tasks of its merge again", body: "This reverts commit 0a1b2c3d4e.\n\nRepair-Task: AAA-010\n", changed: code},
		{name: "a revert does not open another task", body: "This reverts commit 0a1b2c3d4e.\n\nRepair-Task: AAA-002\n", changed: code, refused: []string{"AAA-002 is finished"}},
		{name: "a revert does not turn a ticketed task into a repair", body: "This reverts commit 0a1b2c3d4e.\n\nRepair-Task: AAA-005\n", changed: code, refused: []string{"AAA-005 has a ticket"}},
		{name: "a revert of a commit main does not hold", body: "This reverts commit ffffffffff.\n\nRepair-Task: AAA-010\n", changed: code, refused: []string{"AAA-010 is finished"}},

		{name: "a work package", body: "Work-Package: AAA-005\n", branch: "wp/AAA-005", changed: code},
		{name: "a plan change", body: "Work-Package: PLAN\n", branch: "plan/update-a", changed: []string{planFile}},
		{name: "the standing package", body: "Work-Package: AAA-004\n", changed: code},
		{name: "a package branch without its line", branch: "wp/AAA-005", changed: code},
		{name: "a wrong report", branch: "wrong/AAA-005-rev2", changed: []string{"docs/ledger/plan/wrong/AAA-005-rev2.yaml"}},
		{name: "a branch that only begins like a package", branch: "wp/repair", changed: code, refused: []string{"holds no line"}},
		{name: "a plan change without a line", branch: "plan/update-a", changed: []string{planFile, "docs/a.md"}},
		{name: "a plan branch that changes no plan file", branch: "plan/update-a", changed: code, refused: []string{"holds no line"}},
		{name: "the dependency bot", author: bot, branch: "dependabot/npm/a", changed: []string{"package.json"}},
		{name: "a rotation of the release key", changed: []string{keyFile, "docs/SECURITY.md"}},
		{name: "a rotation that carries other work", changed: []string{keyFile, "core/a.go"}, refused: []string{"holds no line"}},
		{name: "documents only", changed: []string{"docs/a.md", "docs/img/a.png", "README.md", "platform/a/README.md", "CLAUDE.md"}},
		{name: "documents only, with a finished task", body: "Repair-Task: AAA-002\n", changed: []string{"docs/a.md"}, refused: []string{"AAA-002 is finished"}},
		{name: "documents and code", changed: []string{"docs/a.md", "core/a.go"}, refused: []string{"holds no line"}},
		{name: "a data file under docs", changed: []string{"docs/contracts/a.yaml"}, refused: []string{"holds no line"}},
		{name: "Markdown that a product carries", changed: []string{"products/a/agents/role.md"}, refused: []string{"holds no line"}},
		{name: "no changed file", refused: []string{"holds no line"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := at(base, c.body, c.changed...)
			p.branch, p.author = c.branch, c.author
			got, _, err := p.judge()
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(c.refused) {
				t.Fatalf("refused %q, want %q", got, c.refused)
			}
			for i, want := range c.refused {
				if !strings.Contains(got[i], want) {
					t.Errorf("reason %q does not hold %q", got[i], want)
				}
			}
		})
	}
}

// What the guard cannot read is a fault of the run, never a pass.
func TestUnreadable(t *testing.T) {
	for name, tree := range map[string]map[string]string{
		"a row that is not whole": {planFile: planHead + "- id: AAA-001\n  title: \"Not whole\"\n"},
		"no plan":                 {},
	} {
		if _, _, err := at(tree, "Repair-Task: AAA-001\n", "core/a.go").judge(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	p := at(base, "Repair-Task: AAA-001\n", "core/a.go")
	p.booked = func() (map[string]string, error) { return nil, errors.New("plan.py failed") }
	if _, _, err := p.judge(); err == nil {
		t.Error("the merges could not be read: no error")
	}
}

// The merges of main take seconds to read: a pull request that joins many tasks reads them once.
func TestTheMergesAreReadOnce(t *testing.T) {
	p, asked := at(base, strings.Repeat("Repair-Task: AAA-001\nRepair-Task: AAA-008\n", 20), "core/a.go"), 0
	p.booked = func() (map[string]string, error) { asked++; return nil, nil }
	if refused, _, err := p.judge(); err != nil || len(refused) != 0 || asked != 1 {
		t.Errorf("refused %q, error %v, asked %d times, want once", refused, err, asked)
	}
}

// history is a repository of a test. A commit is made at the day it is given, in 2026.
type history struct {
	t   *testing.T
	dir string
}

func (h history) do(day string, args ...string) string {
	h.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- git with the test's own arguments in its temporary folder
	cmd.Dir = h.dir
	if day != "" {
		cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE=2026-"+day+"T12:00:00Z")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (h history) commit(day, message string, files map[string]string) string {
	h.t.Helper()
	for f, text := range files {
		f = filepath.Join(h.dir, f)
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
	h.do("", "add", ".")
	h.do(day, "commit", "-q", "--allow-empty", "-m", message)
	return h.do("", "rev-parse", "HEAD")
}

// The command on a real history, with the plan.py of this repository: the plan and the merges of the base commit decide,
// a file that only main changed after the branch was cut is not a change of the pull request, and the day a pull request
// was opened decides whether a refusal is red.
func TestRun(t *testing.T) {
	tool, err := os.ReadFile("../../../../" + planTool)
	if err != nil {
		t.Fatal(err)
	}
	h := history{t, t.TempDir()}
	h.do("", "init", "-q", "-b", "main")
	cut := h.commit("01-01", "feat: the plan", base)
	h.commit("01-02", "feat: the tool", map[string]string{planTool: string(tool)})
	booking := h.commit("02-01", "fix: a\n\nRepair-Task: AAA-010\n", nil)
	before := h.commit("02-02", "fix: a part of b\n\nRepair-Task: AAA-008\nPlan-Booking: none AAA-008\n", nil)
	withRow := base[planFile] + row("BBB-001", "0", "false", "false")
	main := h.commit("03-01", "feat: the guard, and a row", map[string]string{self: "package main\n", planFile: withRow})
	h.commit("03-02", "docs(plan): rows made from issues", map[string]string{
		rowsDir + "/CCC-001.yaml": made("CCC-001", "false"), rowsDir + "/CCC-002.yaml": made("CCC-002", "true"),
		rowsDir + "/CCC-003.yaml": made("CCC-003", "false"), rowsDir + "/CCC-004.yaml": made("CCC-004", "false"),
		doneDir + "CCC-004.yaml": marker("CCC-004", "0")})
	issues := h.commit("03-03", "fix: d\n\nRepair-Task: CCC-003\n", nil)
	broken := map[string]string{} // a main whose rows cannot be read
	for name, file := range map[string][2]string{
		"both": {"AAA-001", made("AAA-001", "false")}, "no row": {"CCC-006", "a: [\n"},
		"no YAML": {"CCC-006", made("CCC-006", "false") + "title: \"not closed\n"}, "other id": {"CCC-006", made("CCC-007", "false")},
	} {
		h.do("", "checkout", "-q", "--detach", issues)
		broken[name] = h.commit("03-04", "docs(plan): "+name, map[string]string{rowsDir + "/" + file[0] + ".yaml": file[1]})
	}
	h.do("", "checkout", "-q", "-b", "fix/own-issue", issues)
	ownIssue := h.commit("03-05", "fix: own row", map[string]string{rowsDir + "/CCC-005.yaml": made("CCC-005", "false")})
	h.do("", "checkout", "-q", "-b", "fix/a", cut)
	code := h.commit("01-03", "fix: c", map[string]string{"core/a.go": "package a\n"})
	h.do("", "checkout", "-q", "-b", "fix/own", main)
	own := h.commit("03-02", "fix: own row", map[string]string{planFile: withRow + row("BBB-002", "0", "false", "false")})
	h.do("", "checkout", "-q", "-b", "other", cut)
	side := h.commit("01-05", "fix: never merged\n\nRepair-Task: AAA-010\n", map[string]string{"core/b.go": "package b\n"})

	// The command runs in tools/guards, below the root of the repository.
	below := filepath.Join(h.dir, "tools", "guards")
	if err := os.MkdirAll(below, 0o750); err != nil {
		t.Fatal(err)
	}
	was, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(below); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(was) }()
	const old, young = "2026-02-15T08:00:00Z", "2026-03-15T08:00:00Z"
	for _, c := range []struct {
		name, base, head, body, opened string
		code                           int
		says                           string
	}{
		{"an open task", main, code, "Repair-Task: AAA-001\n", young, 0, "passes: a repair"},
		{"an open task a merge names without finishing it", main, code, "Repair-Task: AAA-008\n", young, 0, "passes: a repair"},
		{"no line, opened after the guard came", main, code, "\n", young, 1, "refused: the body holds no line"},
		{"no line, opened before the guard came", main, code, "\n", old, 0, "would refuse: the body holds no line"},
		{"no line, and nobody says when it was opened", main, code, "\n", "", 1, "refused: the body holds no line"},
		{"no line, and main has no guard", before, code, "\n", young, 0, "would refuse: the body holds no line"},
		{"a task finished by its marker", main, code, "Repair-Task: AAA-002\n", young, 1, "refused: AAA-002 is finished: its done marker"},
		{"the same, opened before", main, code, "Repair-Task: AAA-002\n", old, 0, "would refuse: AAA-002 is finished"},
		{"a task finished by its merge", main, code, "Repair-Task: AAA-010\n", young, 1, "refused: AAA-010 is finished: the merge " + booking},
		{"a base without the tool of the plan", cut, code, "Repair-Task: AAA-001\n", "", 2, "could not judge"},
		{"the revert of that merge", main, code, "This reverts commit " + booking + ".\nRepair-Task: AAA-010\n", young, 0, "passes: a repair"},
		{"a revert of a commit that is not on main", main, code, "This reverts commit " + side + ".\nRepair-Task: AAA-010\n", young, 1, "refused: AAA-010 is finished"},
		{"a task with a ticket", main, code, "Repair-Task: AAA-005\n", young, 1, "write the line 'Work-Package: AAA-005'"},
		{"a joined pull request", main, code, "Repair-Task: AAA-001\nRepair-Task: AAA-005\nRepair-Task: AAA-010\n", young, 0, "note: AAA-010 is finished"},
		{"a task only the branch adds", main, own, "Repair-Task: BBB-002\n", young, 1, "refused: BBB-002 is not a task"},
		{"a task that came to main after the branch was cut", main, code, "Repair-Task: BBB-001\n", young, 0, "passes: a repair"},
		{"a task made from an issue", issues, code, "Repair-Task: CCC-001\n", young, 0, "passes: a repair, task CCC-001"},
		{"an entry of the plan file beside rows made from issues", issues, code, "Repair-Task: AAA-001\n", young, 0, "passes: a repair"},
		{"a dropped task made from an issue", issues, code, "Repair-Task: CCC-002\n", young, 1, "refused: CCC-002 is dropped"},
		{"a task made from an issue, finished by its merge", issues, code, "Repair-Task: CCC-003\n", young, 1, "refused: CCC-003 is finished: the merge " + issues},
		{"a task made from an issue, finished by its marker", issues, code, "Repair-Task: CCC-004\n", young, 1, "refused: CCC-004 is finished: its done marker"},
		{"a finished one beside an open one, both made from issues", issues, code, "Repair-Task: CCC-003\nRepair-Task: CCC-001\n", young, 0, "note: CCC-003 is finished"},
		{"an ID with no row in either place", issues, code, "Repair-Task: CCC-009\n", young, 1, "refused: CCC-009 is not a task"},
		{"a row made from an issue after this base", main, code, "Repair-Task: CCC-001\n", young, 1, "refused: CCC-001 is not a task"},
		{"a file of a row only the branch adds", issues, ownIssue, "Repair-Task: CCC-005\n", young, 1, "refused: CCC-005 is not a task"},
		{"an ID in both places", broken["both"], code, "Repair-Task: AAA-001\n", young, 2, "AAA-001 stands in"},
		{"a file that holds no row", broken["no row"], code, "Repair-Task: CCC-001\n", young, 2, "could not judge"},
		{"a file that is no YAML", broken["no YAML"], code, "Repair-Task: CCC-001\n", young, 2, "not valid YAML"},
		{"a file with the row of another ID", broken["other id"], code, "Repair-Task: CCC-001\n", young, 2, "its id is"},
		{"a base that does not exist", "nowhere", code, "Repair-Task: AAA-001\n", young, 2, "could not judge"},
		{"a day that is not one", main, code, "\n", "yesterday", 2, "could not judge"},
	} {
		body := filepath.Join(t.TempDir(), "body.txt")
		if err := os.WriteFile(body, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if got := run([]string{"-base", c.base, "-head", c.head, "-body-file", body, "-branch", "fix/a", "-opened", c.opened}, &out); got != c.code || !strings.Contains(out.String(), c.says) {
			t.Errorf("%s: exit %d, want %d with %q; output:\n%s", c.name, got, c.code, c.says, out.String())
		}
	}
}

// The guard judges only what calls it, and a shallow checkout or a missing tool would stop it.
func TestTheWorkflowCallsTheGuard(t *testing.T) {
	b, err := os.ReadFile("../../../../.github/workflows/work-package.yaml")
	if err != nil {
		t.Fatal(err)
	}
	head, job, ok := strings.Cut(string(b), "\n  frozen-paths:\n")
	if !ok {
		t.Fatal("work-package.yaml has no job frozen-paths")
	}
	if want := "\n  PR_CREATED: ${{ github.event.pull_request.created_at }}\n"; !strings.Contains(head, want) {
		t.Errorf("work-package.yaml does not hold %q", want)
	}
	for _, want := range []string{
		"fetch-depth: 0",
		"pip install --quiet pyyaml",
		"        if: ${{ !cancelled() && github.event_name == 'pull_request' }}\n",
		`go run ./cmd/repair-task -base "$(git rev-parse HEAD^1)" -head "$(git rev-parse HEAD^2)" -body-file "$RUNNER_TEMP/body.txt" -branch "$PR_BRANCH" -author "$PR_AUTHOR" -opened "$PR_CREATED"`,
	} {
		if !strings.Contains(job, want) {
			t.Errorf("the job frozen-paths does not hold: %s", want)
		}
	}
}
