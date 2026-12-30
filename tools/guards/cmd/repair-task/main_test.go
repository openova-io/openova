package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func row(id, rev, repeatable, dropped string) string {
	return "- id: " + id + "\n  title: \"A title\"\n  budget:\n    files: 1\n  repeatable: " + repeatable +
		"\n  ticket_rev: " + rev + "\n  dropped: " + dropped + "\n  delivers: \"A sentence: with a colon.\"\n"
}

func marker(id, rev string) string {
	return "schema: openova.io/plan-done/v1\nid: " + id + "\nticket_rev: " + rev + "\n"
}

// base is the tree of main in these tests. AAA-009 stands only in the list epics, not among the packages.
var base = map[string]string{
	planFile: "epics:\n- id: AAA-009\n  dropped: false\npackages:\n" + row("AAA-001", "0", "false", "false") +
		row("AAA-002", "0", "false", "false") + row("AAA-003", "0", "false", "true") + row("AAA-004", "0", "true", "false") +
		row("AAA-005", "2", "false", "false") + row("AAA-006", "0", "false", "false") + "- id: AAA-007\n  title: \"Not whole\"\n" +
		row("AAA-008", "0", "false", "false"),
	doneDir + "AAA-002.yaml": marker("AAA-002", "0") + "merged_commit: 0123456789012345678901234567890123456789\n",
	doneDir + "AAA-006.yaml": marker("AAA-006", "1"), // the marker of another ticket_rev closes nothing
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
		{name: "a marker of another ticket_rev", body: "Repair-Task: AAA-006\n", changed: code},

		{name: "no line", body: "A repair.\n", branch: "fix/a", changed: code, refused: []string{"holds no line"}},
		{name: "no line on a branch with another name", branch: "docs/a", changed: []string{"docs/a.md"}, refused: []string{"holds no line"}},
		{name: "the ID only in running text", body: "See Repair-Task: AAA-001\n", changed: code, refused: []string{"holds no line"}},
		{name: "an unknown task", body: "Repair-Task: ZZZ-999\n", changed: code, refused: []string{"ZZZ-999 is not a task"}},
		{name: "an ID outside the packages", body: "Repair-Task: AAA-009\n", changed: code, refused: []string{"AAA-009 is not a task"}},
		{name: "a done task", body: "Repair-Task: AAA-002\n", changed: code, refused: []string{"AAA-002 is done"}},
		{name: "a dropped task", body: "Repair-Task: AAA-003\n", changed: code, refused: []string{"AAA-003 is dropped"}},
		{name: "a standing package", body: "Repair-Task: AAA-004\n", changed: code, refused: []string{"AAA-004 is a standing package"}},
		{name: "a package with a ticket", body: "Repair-Task: AAA-005\n", changed: code, refused: []string{"AAA-005 is a package with a ticket"}},
		{name: "an open and a done task", body: "Repair-Task: AAA-001\nRepair-Task: AAA-002\n", changed: code, refused: []string{"AAA-002 is done"}},
		{name: "two IDs in one line", body: "Repair-Task: AAA-001, AAA-008\n", changed: code, refused: []string{"not one ID"}},
		{name: "an empty line", body: "Repair-Task:\nAAA-001\n", changed: code, refused: []string{"not one ID"}},

		{name: "a work package", body: "Work-Package: AAA-005\n", branch: "wp/AAA-005", changed: code},
		{name: "a package branch without its line", branch: "wp/AAA-005", changed: code},
		{name: "a wrong report", branch: "wrong/AAA-005-rev2", changed: []string{"docs/ledger/plan/wrong/AAA-005-rev2.yaml"}},
		{name: "a branch that only begins like a package", branch: "wp/repair", changed: code, refused: []string{"holds no line"}},
		{name: "a plan change without a line", branch: "plan/update-a", changed: []string{planFile, "docs/a.md"}},
		{name: "a plan branch that changes no plan file", branch: "plan/update-a", changed: code, refused: []string{"holds no line"}},
		{name: "the dependency bot", author: bot, branch: "dependabot/npm/a", changed: []string{"package.json"}},
		{name: "a rotation of the release key", changed: []string{keyFile, "docs/SECURITY.md"}},
		{name: "a rotation that carries other work", changed: []string{keyFile, "core/a.go"}, refused: []string{"holds no line"}},
		{name: "the record of the key alone", changed: []string{"docs/SECURITY.md"}, refused: []string{"holds no line"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := pullRequest{body: c.body, branch: c.branch, author: c.author, changed: c.changed,
				read: func(f string) (string, bool, error) { s, ok := base[f]; return s, ok, nil }}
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

// A plan the guard cannot read is a fault of the run, never a pass.
func TestUnreadablePlan(t *testing.T) {
	for name, tree := range map[string]map[string]string{"a row that is not whole": base, "no plan": {}} {
		p := pullRequest{body: "Repair-Task: AAA-007\n", changed: []string{"core/a.go"},
			read: func(f string) (string, bool, error) { s, ok := tree[f]; return s, ok, nil }}
		if _, _, err := p.judge(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The command on a real history: the plan of the base commit decides, so a branch cannot open its own task,
// and a file that only main changed after the branch was cut is not a change of the pull request.
func TestRunReadsThePlanAtTheBase(t *testing.T) {
	dir := t.TempDir()
	do := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- git with the test's own arguments in its temporary folder
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(files map[string]string) string {
		t.Helper()
		for f, text := range files {
			f = filepath.Join(dir, f)
			if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		do("add", ".")
		do("commit", "-q", "-m", "c")
		return do("rev-parse", "HEAD")
	}
	do("init", "-q", "-b", "main")
	cut := commit(base)
	withRow := base[planFile] + row("BBB-001", "0", "false", "false")
	do("checkout", "-q", "-b", "fix/a")
	code := commit(map[string]string{"core/a.go": "package a\n"})
	own := commit(map[string]string{planFile: withRow})
	do("checkout", "-q", "main")
	merged := commit(map[string]string{planFile: withRow})

	// The command runs in tools/guards, below the root of the repository.
	below := filepath.Join(dir, "tools", "guards")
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
	for _, c := range []struct {
		name, base, head, body string
		code                   int
		says                   string
	}{
		{"an open task", cut, code, "Repair-Task: AAA-001\n", 0, "passes"},
		{"a done task", cut, code, "Repair-Task: AAA-002\n", 1, "AAA-002 is done"},
		{"no line", cut, code, "\n", 1, "holds no line"},
		{"no line, and main changed the plan meanwhile", merged, code, "\n", 1, "holds no line"},
		{"a task only the branch adds", cut, own, "Repair-Task: BBB-001\n", 1, "BBB-001 is not a task"},
		{"the same task once it is on main", merged, code, "Repair-Task: BBB-001\n", 0, "passes"},
		{"a base that does not exist", "nowhere", code, "Repair-Task: AAA-001\n", 2, "could not judge"},
	} {
		body := filepath.Join(t.TempDir(), "body.txt")
		if err := os.WriteFile(body, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if got := run([]string{"-base", c.base, "-head", c.head, "-body-file", body, "-branch", "fix/a"}, &out); got != c.code || !strings.Contains(out.String(), c.says) {
			t.Errorf("%s: exit %d, want %d with %q; output:\n%s", c.name, got, c.code, c.says, out.String())
		}
	}
}

// The guard judges only what calls it: every pull request and every commit of a merge group.
func TestTheWorkflowCallsTheGuard(t *testing.T) {
	b, err := os.ReadFile("../../../../.github/workflows/work-package.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{
		`go run ./cmd/repair-task -base "$(git rev-parse HEAD^1)" -head "$(git rev-parse HEAD^2)" -body-file "$RUNNER_TEMP/body.txt" -branch "$PR_BRANCH" -author "$PR_AUTHOR"`,
		`go run ./cmd/repair-task -base "$commit^" -head "$commit" -body-file "$RUNNER_TEMP/body.txt" -author "$(git log -1 --format=%an "$commit")"`,
	} {
		if !strings.Contains(string(b), call) {
			t.Errorf("work-package.yaml does not hold: %s", call)
		}
	}
}
