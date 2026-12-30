// Package planbooking holds no code. Its test runs scripts/plan.py over a scratch repository and holds the rules by which a merge
// on main books the tasks it names (docs/PROTOCOL.md 11.4, Repairs).
package planbooking

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const unbooked = "docs/ledger/plan/unbooked.yaml"

// pkg is one package of the scratch plan: a repair without a ticket, unless a field says otherwise.
type pkg struct {
	id         string
	rev        int
	dropped    bool
	repeatable bool
	after      []string
	touches    []string
}

type repo struct {
	t   *testing.T
	dir string
	at  int // seconds after the start of the scratch history
}

func (r *repo) run(env []string, stdin string, name string, args ...string) (string, string, int) {
	r.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdin = r.dir, strings.NewReader(stdin)
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.invalid"), env...)
	var out, log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &log
	err := cmd.Run()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		r.t.Fatalf("%s: %v", name, err)
	}
	return out.String(), log.String(), cmd.ProcessState.ExitCode()
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	out, log, code := r.run(nil, "", "git", args...)
	if code != 0 {
		r.t.Fatalf("git %v: exit %d\n%s", args, code, log)
	}
	return strings.TrimSpace(out)
}

func (r *repo) plan(args ...string) (string, string, int) {
	r.t.Helper()
	return r.run(nil, "", "python3", append([]string{"scripts/plan.py"}, args...)...)
}

func (r *repo) write(path, text string) {
	r.t.Helper()
	full := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// commit makes one commit of everything in the work tree with the given message and returns its id.
func (r *repo) commit(message string) string {
	r.t.Helper()
	r.at++
	date := fmt.Sprintf("2026-12-01T02:00:%02d+04:00", r.at)
	r.git("add", ".")
	if _, log, code := r.run([]string{"GIT_COMMITTER_DATE=" + date, "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z"}, message, "git", "commit", "--quiet", "--allow-empty", "-F", "-"); code != 0 {
		r.t.Fatalf("git commit: %s", log)
	}
	return r.git("rev-parse", "HEAD")
}

// merge is a commit on main.
func (r *repo) merge(message string) string {
	r.t.Helper()
	sha := r.commit(message)
	r.git("update-ref", "refs/remotes/origin/main", sha)
	return sha
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	tool, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "plan.py"))
	if err != nil {
		t.Fatal(err)
	}
	var packages []map[string]any
	for _, p := range []pkg{
		{id: "FND-001"}, {id: "FND-002"}, {id: "FND-003"},
		{id: "FND-004", dropped: true},
		{id: "FND-005", rev: 1, touches: []string{"a.txt"}},
		{id: "FND-006", rev: 1, repeatable: true, touches: []string{"docs/ledger/plan/done/**"}},
		{id: "FND-007", rev: 1, after: []string{"FND-001"}, touches: []string{"b.txt", "docs/ledger/plan/done/FND-007.yaml"}},
	} {
		list := func(l []string) []string { return append([]string{}, l...) }
		packages = append(packages, map[string]any{
			"id": p.id, "title": p.id, "area": "FND", "epic": nil, "type": "fix", "wave": "W4", "size": "S", "lane": "GATE",
			"depends_on": []string{}, "after": list(p.after), "touches": list(p.touches), "resources": []string{}, "flips": []string{},
			"implements": []string{}, "proven_by": nil, "precondition": nil, "acceptance": []string{}, "rollback": "revert", "adr": nil,
			"due": nil, "budget": nil, "repeatable": p.repeatable, "ticket_rev": p.rev, "dropped": p.dropped, "delivers": "x",
		})
	}
	budget := map[string]int{"files": 15, "lines": 600}
	plan, err := json.Marshal(map[string]any{ // JSON is YAML
		"schema": "openova.io/plan/v1", "lanes": []string{"GATE"}, "resources": []string{}, "locks": []string{}, "bootstrap": []string{},
		"limits":  map[string]int{"executors": 9, "open_prs": 9, "in_progress_per_lane": 9, "spikes": 9},
		"budgets": map[string]any{"XS": budget, "S": budget, "M": budget}, "adr_next": 1, "epics": []string{}, "packages": packages,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet", "--initial-branch=main")
	r.write(".gitignore", "__pycache__/\n")
	r.write("scripts/plan.py", string(tool))
	r.write("docs/ledger/plan.yaml", string(plan))
	r.write("docs/ledger/gates.yaml", "checks: []\n")
	r.merge("chore: the start")
	return r
}

// books fails the test unless exactly these lines "<task> <commit>" are booked; it returns what the tool says it did not book.
func (r *repo) books(want ...string) string {
	r.t.Helper()
	out, log, code := r.plan("booked", "--no-fetch")
	if code != 0 {
		r.t.Fatalf("booked: exit %d\n%s", code, log)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			got = append(got, f[0]+" "+f[1])
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		r.t.Fatalf("booked:\n%s\nwant:\n%s\nnot booked:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), log)
	}
	return log
}

func (r *repo) state(id, want string) {
	r.t.Helper()
	if out, log, _ := r.plan("state", id, "--no-fetch"); strings.TrimSpace(out) != want {
		r.t.Fatalf("state %s = %q, want %q\n%s", id, strings.TrimSpace(out), want, log)
	}
}

func TestTheMergeBooksItsTasks(t *testing.T) {
	r := newRepo(t)
	r.state("FND-001", "planned")
	one := r.merge("fix: one (#1)\n\nText.\n\nRepair-Task: FND-001\nRepair-Task: FND-002\n\nUnsigned: x\nCo-Authored-By: a <a@a.invalid>\n")
	r.merge("fix: prose (#2)\n\nA sentence that ends in Repair-Task: FND-003\nbooks nothing.\n")
	r.books("FND-001 "+one, "FND-002 "+one)
	r.state("FND-001", "merged")
	r.state("FND-003", "planned")

	three := r.merge("fix: three (#3)\n\nWork-Package: FND-003\n")
	r.merge("fix: more of one (#4)\n\nRepair-Task: FND-001\n")
	r.books("FND-001 "+one, "FND-002 "+one, "FND-003 "+three) // the first merge counts
}

// The committer's date counts, in UTC: 02:00 at +04:00 is the evening of the day before.
func TestTheDateIsTheMergesInUTC(t *testing.T) {
	r := newRepo(t)
	sha := r.merge("fix: one\n\nRepair-Task: FND-001\n")
	if out, _, _ := r.plan("booked", "--no-fetch"); out != "FND-001 "+sha+" 2026-11-30T22:00:02Z\n" {
		t.Fatalf("booked: %q", out)
	}
}

func TestWhatIsNotBookedIsNamed(t *testing.T) {
	r := newRepo(t)
	r.merge("fix: many\n\nRepair-Task: FND-004\nWork-Package: FND-005\nWork-Package: FND-006\nRepair-Task: FND-999\nWork-Package: PLAN\n")
	log := r.books()
	for _, want := range []string{"FND-004, which is dropped", "FND-005, which has a ticket and no done marker", "FND-999, which is not in the plan"} {
		if !strings.Contains(log, want) {
			t.Errorf("%q is not in:\n%s", want, log)
		}
	}
	if strings.Contains(log, "FND-006") || strings.Contains(log, "PLAN") {
		t.Errorf("a standing package and a plan change are never done and need no line:\n%s", log)
	}
	r.state("FND-005", "planned")
}

func TestAMergeOfATaskThatHasItsMarkerChangesNothing(t *testing.T) {
	r := newRepo(t)
	r.write("docs/ledger/plan/done/FND-001.yaml", "schema: openova.io/plan-done/v1\nid: FND-001\nticket_rev: 0\n")
	r.merge("chore: the marker")
	r.merge("fix: one\n\nRepair-Task: FND-001\n")
	if log := r.books(); log != "" {
		t.Errorf("want no line, got:\n%s", log)
	}
	r.state("FND-001", "merged")
}

func TestARevertUnbooks(t *testing.T) {
	for _, c := range []struct {
		name string
		text func(sha, title string) string
	}{
		{"by its commit", func(sha, title string) string {
			return fmt.Sprintf("Revert \"%s\" (#2)\n\nThis reverts commit %s.\n", title, sha)
		}},
		{"by a short commit under another title", func(sha, title string) string {
			return "fix: back out one\n\nThis reverts commit " + sha[:10] + ".\n"
		}},
		{"by its title", func(sha, title string) string { return fmt.Sprintf("Revert \"%s\" (#2)\n", title) }},
		{"by its title without the number", func(sha, title string) string {
			return fmt.Sprintf("Revert \"%s\" (#2)\n", title[:strings.LastIndex(title, " (#")])
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRepo(t)
			first := r.merge("fix: one (#1)\n\nRepair-Task: FND-001\n")
			title := "fix: one (#1)"
			r.books("FND-001 " + first)
			back := c.text(first, title)
			second := r.merge(back)
			r.books()
			r.state("FND-001", "planned")
			// The revert of the revert puts the work back, and with it the booking.
			r.merge(c.text(second, strings.SplitN(back, "\n", 2)[0]))
			r.books("FND-001 " + first)
		})
	}
	t.Run("once for each revert", func(t *testing.T) {
		r := newRepo(t)
		first := r.merge("fix: one\n\nRepair-Task: FND-001\n")
		r.merge("fix: one\n\nRepair-Task: FND-002\n")
		r.merge("Revert \"fix: one\"\n")
		r.books("FND-001 " + first)
	})
	t.Run("and a new merge books again", func(t *testing.T) {
		r := newRepo(t)
		first := r.merge("fix: one (#1)\n\nRepair-Task: FND-001\n")
		r.merge("Revert \"fix: one (#1)\" (#2)\n\nThis reverts commit " + first + ".\n")
		again := r.merge("fix: one (#1)\n\nRepair-Task: FND-001\n")
		r.books("FND-001 " + again)
	})
}

// A revert that names the task it opens again does not book it, whichever way it says what it reverts; it may book another one.
func TestARevertUnbooksTheTaskItNames(t *testing.T) {
	for name, how := range map[string]string{"by its commit": "Revert \"fix: one (#1)\" (#2)\n\nThis reverts commit %s.\n", "by its title": "Revert \"fix: one (#1)\" (#2)\n"} {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			first := r.merge("fix: one (#1)\n\nRepair-Task: FND-001\n")
			back := strings.Replace(how, "%s", first, 1) + "\nRepair-Task: FND-001\nRepair-Task: FND-002\n"
			second := r.merge(back)
			if log := r.books("FND-002 " + second); !strings.Contains(log, second[:12]+" names FND-001, which is a task of the commit it reverts") {
				t.Errorf("the task that the revert opens again is not named:\n%s", log)
			}
			r.state("FND-001", "planned")
			// The revert of the revert names it too: the first merge stands again and books it.
			r.merge("Revert the revert\n\nThis reverts commit " + second + ".\n\nRepair-Task: FND-001\n")
			if log := r.books("FND-001 " + first); log != "" {
				t.Errorf("a booked task still has a line:\n%s", log)
			}
		})
	}
}

// One "Plan-Booking: none" in a merge of several tasks keeps open what it says. When it does not say it, nothing is booked and each task is named.
func TestAMergeOfSeveralTasksKeepsOpenWhatItSays(t *testing.T) {
	const three = "fix: three (#1)\n\n* fix: a\n\nRepair-Task: FND-001\n%s\n\n* fix: b\n\nRepair-Task: FND-002\n\n* fix: c\n\nRepair-Task: FND-003\n"
	for line, kept := range map[string][]string{
		"Plan-Booking: none FND-001":          {"FND-001"},
		"Plan-Booking: none FND-001, FND-003": {"FND-001", "FND-003"},
		"Plan-Booking: none":                  {"FND-001", "FND-002", "FND-003"},
		"Plan-Booking: none FND-009":          {"FND-001", "FND-002", "FND-003"},
		"plan-booking: later":                 {"FND-001", "FND-002", "FND-003"},
	} {
		t.Run(line, func(t *testing.T) {
			r := newRepo(t)
			sha := r.merge(strings.Replace(three, "%s", line, 1))
			var want []string
			for _, id := range []string{"FND-001", "FND-002", "FND-003"} {
				if !strings.Contains(strings.Join(kept, " "), id) {
					want = append(want, id+" "+sha)
				}
			}
			log := r.books(want...)
			for _, id := range kept {
				if !strings.Contains(log, sha[:12]+" names "+id+", which is kept open") {
					t.Errorf("%s is kept open without a word:\n%s", id, log)
				}
			}
			if len(kept) == 3 && strings.Count(log, "does not say which of its tasks") != 3 {
				t.Errorf("the unclear line is not named for each task:\n%s", log)
			}
		})
	}
}

// A line that only looks like a task line books nothing, and each one is named with its commit.
func TestAFaultyTaskLineIsNamed(t *testing.T) {
	r := newRepo(t)
	faulty := []string{"repair-task: FND-001", "  Repair-Task: FND-001", "* Repair-Task: FND-002", "Repair-Task: FND-001, FND-002", "Work-Package: FND-003 (part one)", "Repair-Task:"}
	sha := r.merge("fix: forms (#1)\n\n" + strings.Join(faulty, "\n\n") + "\n\nWork-Package: PLAN\n\nThe line Repair-Task: FND-001 in a sentence.\n")
	other := r.merge("fix: the same fault (#2)\n\nrepair-task: FND-001\n")
	log := r.books()
	for _, line := range faulty {
		if want := "not booked: " + sha[:12] + " names " + strings.TrimSpace(line) + ", which is no task line"; !strings.Contains(log, want) {
			t.Errorf("%q is not in:\n%s", want, log)
		}
	}
	if !strings.Contains(log, other[:12]+" names repair-task: FND-001") || strings.Count(log, "\n") != len(faulty)+1 {
		t.Errorf("want one line for each faulty line of each commit:\n%s", log)
	}
}

func TestAMergeThatDidNotFinishItsTask(t *testing.T) {
	r := newRepo(t)
	r.merge("fix: part one\n\nRepair-Task: FND-001\nPlan-Booking: none\n")
	r.books()
	r.state("FND-001", "planned")

	// A merge that is on main without that line is named in the file.
	part := r.merge("fix: part two\n\nRepair-Task: FND-001\nRepair-Task: FND-002\n")
	r.write(unbooked, "FND-001: ["+part+"]\n")
	r.merge("docs: the plan")
	if log := r.books("FND-002 " + part); !strings.Contains(log, "FND-001, which is kept open by "+unbooked) {
		t.Errorf("the task that is kept open is not named:\n%s", log)
	}
	r.state("FND-001", "planned")

	last := r.merge("fix: the rest\n\nRepair-Task: FND-001\n")
	if log := r.books("FND-001 "+last, "FND-002 "+part); log != "" {
		t.Errorf("a finished task still has a line:\n%s", log)
	}
}

func TestAnUnreadableListOfUnfinishedMergesStops(t *testing.T) {
	for _, text := range []string{"FND-001: [abc1234]\n", "FND-001: 12\n", "- FND-001\n", "FND-001: [\n"} {
		r := newRepo(t)
		r.write(unbooked, text)
		r.merge("docs: the plan")
		if _, log, code := r.plan("booked", "--no-fetch"); code != 3 || !strings.Contains(log, unbooked) {
			t.Errorf("%q: exit %d, want 3 and the name of the file:\n%s", text, code, log)
		}
	}
}

// validate refuses, in the pull request that brings it, a list that would stop every later reading of the plan.
func TestValidateReadsTheListOfUnfinishedMerges(t *testing.T) {
	linter, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "ticket-lint.py"))
	if err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("a1", 20)
	for text, bad := range map[string]bool{
		"": false, "# none\n": false, "FND-001: [" + full + "]\n": false,
		"FND-001: [abc1234]\n": true, "FND-001: " + full + "\n": true, "FND-001: 12\n": true, "- FND-001\n": true, "FND-001: [\n": true,
		"FND-999: [" + full + "]\n": true,
	} {
		r := newRepo(t)
		r.write("scripts/ticket-lint.py", string(linter))
		r.write(unbooked, text)
		out, log, code := r.plan("validate", "--no-fetch")
		if named := strings.Contains(out, unbooked); named != bad || bad && code != 1 {
			t.Errorf("%q: exit %d, the file is named: %v, want %v\n%s%s", text, code, named, bad, out, log)
		}
	}
}

func TestAShallowCheckoutIsRefused(t *testing.T) {
	r := newRepo(t)
	r.merge("fix: one\n\nRepair-Task: FND-001\n")
	r.merge("fix: other\n")
	short := &repo{t: t, dir: filepath.Join(t.TempDir(), "short")}
	r.git("clone", "--quiet", "--depth", "1", "file://"+r.dir, short.dir)
	if out, log, code := short.plan("state", "FND-001", "--no-fetch"); code != 3 || !strings.Contains(log, "--unshallow") {
		t.Fatalf("exit %d, want 3 and the way out\n%s%s", code, out, log)
	}
}

func TestCheckPR(t *testing.T) {
	check := func(r *repo, body string) (string, int) {
		r.write("../body.txt", body)
		out, log, code := r.plan("check-pr", "--base", "origin/main", "--head", "HEAD", "--body-file", "../body.txt")
		return out + log, code
	}
	t.Run("a dependency that its merge books is merged", func(t *testing.T) {
		r := newRepo(t)
		work := func() {
			r.write("b.txt", "b\n")
			r.write("docs/ledger/plan/done/FND-007.yaml", "schema: openova.io/plan-done/v1\nid: FND-007\nticket_rev: 1\n")
			r.commit("feat: b")
		}
		work()
		if out, code := check(r, "Work-Package: FND-007\n"); code != 1 || !strings.Contains(out, "rule 4") {
			t.Fatalf("exit %d, want 1 and rule 4: FND-001 is not merged\n%s", code, out)
		}
		r.git("reset", "--quiet", "--hard", "origin/main")
		r.merge("fix: one\n\nRepair-Task: FND-001\n")
		work()
		if out, code := check(r, "Work-Package: FND-007\n"); code != 0 {
			t.Fatalf("exit %d, want 0\n%s", code, out)
		}
	})
	t.Run("a plan change may name an unfinished merge", func(t *testing.T) {
		r := newRepo(t)
		r.write(unbooked, "FND-001: ["+r.git("rev-parse", "HEAD")+"]\n")
		r.commit("docs: the plan")
		if out, code := check(r, "Work-Package: PLAN\n"); code != 0 {
			t.Fatalf("exit %d, want 0\n%s", code, out)
		}
	})
}
