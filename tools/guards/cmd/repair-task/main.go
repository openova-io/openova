// Command repair-task refuses a repair pull request that the plan does not know (docs/PROTOCOL.md 11.4, Repairs).
//
// A repair is a task of the plan, and its pull request names it in a line "Repair-Task: <ID>". A task is an entry of
// docs/ledger/plan.yaml, or a file docs/ledger/plan/issues/<ID>.yaml that cmd/plan-issue made from an issue; the guard
// reads both with the reader of that program, internal/planissue.
// The guard refuses a repair without that line, and one whose line names no open task. Several lines may stand
// in one body; each is judged. Open means: a row of the plan that is not dropped, not a standing package
// (repeatable), has no ticket (a package with a ticket goes in with "Work-Package:", behind the scope fence),
// and is not finished. Finished is what scripts/plan.py calls finished: the done marker of its ticket_rev is on
// main, or a merge on main books it.
//
// Beside a line with an open task, a line with a finished or a ticketed task is a note and no refusal, because a
// pull request that joins several tasks is work the plan knows: another merge can finish one of its tasks while it
// waits, and a ticketed task in it gets its done marker by a plan change, for the merge books only tasks without a ticket.
//
// The plan, the markers, the merges and plan.py itself are read at the base commit, never in the pull request, so a
// branch cannot open its own task.
//
// Every pull request is a repair unless it is one of these:
//   - its body has a line "Work-Package:", or its branch is wp/<ID> or wrong/<ID>-rev<N>: scripts/plan.py check-pr judges it;
//   - it changes a file of the plan itself: scripts/plan.py check-pr judges it as a plan change;
//   - the dependency bot opened it: its package is FND-910;
//   - it changes the release key and nothing beside its copies and its record: scripts/check-release-key.py judges it;
//   - it changes nothing but documents for a reader: Markdown and pictures under docs/, a README.md, the CLAUDE.md of the root.
//
// So a branch with another name is no way around the rule. The list holds only for a body without a line
// Repair-Task: a line that stands there is judged, except beside a line Work-Package.
//
// A pull request that takes a merge back ("This reverts commit <commit>") may name the tasks that merge names,
// although they are finished: the revert opens them again.
//
// With -opened the guard judges only what was opened after it came to main: the time of the commit on main that
// added this file. For an older pull request it prints what it would refuse and passes.
//
// Usage: go run ./cmd/repair-task -base <commit> -head <commit> -body-file <file> [-branch <name>] [-author <login>] [-opened <RFC 3339 time>]
// Exit codes: 0 passes, 1 refused, 2 the guard could not judge.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/planissue"
)

const (
	planFile = "docs/ledger/plan.yaml"
	rowsDir  = "docs/ledger/plan/issues"
	doneDir  = "docs/ledger/plan/done/"
	planTool = "scripts/plan.py"
	self     = "tools/guards/cmd/repair-task/main.go"
	bot      = "dependabot[bot]" // BOT of scripts/plan.py
	keyFile  = "keys/release-cosign.pub"
	id       = `[A-Z]{3}-(?:[0-9]{3}|S[0-9])` // ID_RE of scripts/plan.py
)

var (
	workPackage = regexp.MustCompile(`(?m)^Work-Package:[ \t]*\S+[ \t\r]*$`)
	repairTask  = regexp.MustCompile(`(?m)^Repair-Task:([^\n]*)$`)
	reverts     = regexp.MustCompile(`(?m)^This reverts commit ([0-9a-f]{7,40})\b`) // as merges of scripts/plan.py
	oneID       = regexp.MustCompile(`^` + id + `$`)
	wpBranch    = regexp.MustCompile(`^(?:wp/` + id + `|wrong/` + id + `-rev[0-9]+)$`)
	// planOwn is PLAN_OWN of scripts/plan.py: a change of one of these is judged there as a plan change.
	planOwn = regexp.MustCompile(`^(?:docs/ledger/(?:plan|gates|stability)\.yaml|docs/ledger/plan/.+|scripts/(?:plan|acceptance-gate)\.py)$`)
	// document is a file that only a reader opens. Markdown that a product carries is not one.
	document = regexp.MustCompile(`^(?:docs/.+\.(?:md|png|jpe?g|svg|gif|webp)|(?:.+/)?README\.md|CLAUDE\.md)$`)
	// rotation is every file a rotation of the release key changes (docs/RUNBOOKS.md).
	rotation = map[string]bool{
		keyFile: true,
		"platform/kyverno-policies/chart/files/release-cosign.pub": true,
		"infra/providers/aws/node-image/release-cosign.pub":        true,
		"docs/SECURITY.md": true,
	}
)

// pullRequest is what the guard judges, with its questions to the base commit: read gives a file (ok is false when
// it is not there), rows every task of the plan with its fields, booked the tasks a merge on main finished with that
// merge, message the text of a commit of main (ok is false when main does not hold it).
type pullRequest struct {
	body, branch, author string
	changed              []string
	read                 func(path string) (text string, ok bool, err error)
	rows                 func() (map[string]map[string]string, error)
	booked               func() (map[string]string, error)
	message              func(commit string) (text string, ok bool, err error)
}

// elsewhere says why a pull request without a line Repair-Task needs none; it is empty for a repair.
func (p pullRequest) elsewhere() string {
	if p.author == bot {
		return "a pull request of the dependency bot"
	}
	key, onlyKey, onlyDocs := false, true, len(p.changed) > 0
	for _, f := range p.changed {
		if planOwn.MatchString(f) {
			return "a plan change, judged by scripts/plan.py check-pr"
		}
		key = key || f == keyFile
		onlyKey = onlyKey && rotation[f]
		onlyDocs = onlyDocs && document.MatchString(f)
	}
	switch {
	case key && onlyKey:
		return "a rotation of the release key, judged by scripts/check-release-key.py"
	case onlyDocs:
		return "a change of documents only"
	}
	return ""
}

// judge returns the reasons to refuse the pull request, and one line that says what it was judged as.
func (p pullRequest) judge() (refused []string, as string, err error) {
	if workPackage.MatchString(p.body) || wpBranch.MatchString(p.branch) {
		return nil, "a work package or a plan change, judged by scripts/plan.py check-pr", nil
	}
	lines := repairTask.FindAllStringSubmatch(p.body, -1)
	if len(lines) == 0 {
		if as := p.elsewhere(); as != "" {
			return nil, as, nil
		}
		return []string{"the body holds no line 'Repair-Task: <ID>'"}, "a repair", nil
	}
	plan, err := p.rows()
	if err != nil {
		return nil, "", err
	}
	p.booked = sync.OnceValues(p.booked) // seconds of work, and a joined pull request names many tasks
	undone, err := p.undone()
	if err != nil {
		return nil, "", err
	}
	var tasks, notes []string
	open := false
	for _, l := range lines {
		task := strings.TrimSpace(l[1])
		tasks = append(tasks, task)
		if !oneID.MatchString(task) {
			refused = append(refused, fmt.Sprintf("the line 'Repair-Task:' holds %q, not one ID; write one line for each task", task))
			continue
		}
		why, known, err := p.closed(plan[task], task, undone[task])
		if err != nil {
			return nil, "", err
		}
		switch {
		case known:
			notes = append(notes, task+" "+why)
		case why != "":
			refused = append(refused, task+" "+why)
		default:
			open = true
		}
	}
	as = "a repair, task " + strings.Join(tasks, ", ")
	if !open {
		return append(refused, notes...), as, nil
	}
	for _, n := range notes {
		as += "\nrepair-task: note: " + n
	}
	return refused, as, nil
}

// undone is the set of the tasks named by the merges that the pull request takes back.
func (p pullRequest) undone() (map[string]bool, error) {
	tasks := map[string]bool{}
	for _, r := range reverts.FindAllStringSubmatch(p.body, -1) {
		text, ok, err := p.message(r[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, l := range repairTask.FindAllStringSubmatch(text, -1) {
			tasks[strings.TrimSpace(l[1])] = true
		}
	}
	return tasks, nil
}

// closed says why a task is not an open repair task of the plan; why is empty for an open one. known: the plan knows it as
// work, finished or behind a ticket, so its line may stand beside one with an open task. A finished task that the pull request opens again (undone) counts as open.
func (p pullRequest) closed(row map[string]string, task string, undone bool) (why string, known bool, err error) {
	if row == nil {
		return "is not a task of the plan on main", false, nil
	}
	rev, err := strconv.Atoi(row["ticket_rev"])
	if err != nil || row["dropped"] == "" || row["repeatable"] == "" {
		return "", false, fmt.Errorf("the row of %s in the plan has no readable ticket_rev, dropped or repeatable", task)
	}
	switch {
	case row["dropped"] != "false":
		return "is dropped from the plan", false, nil
	case row["repeatable"] != "false":
		return "is a standing package, not the task of one fault", false, nil
	case rev > 0:
		return "has a ticket: write the line 'Work-Package: " + task + "' instead of 'Repair-Task: " + task + "'; the merge does not book it, its done marker does", true, nil
	case undone:
		return "", false, nil
	}
	marker, ok, err := p.read(doneDir + task + ".yaml")
	if err != nil {
		return "", false, err
	}
	if ok {
		done := map[string]string{}
		for _, l := range strings.Split(marker, "\n") {
			put(done, l)
		}
		if done["id"] == task && done["ticket_rev"] == row["ticket_rev"] {
			return "is finished: its done marker is on main; a new fault is a new task", true, nil
		}
	}
	booked, err := p.booked()
	if err != nil {
		return "", false, err
	}
	if merge := booked[task]; merge != "" {
		return "is finished: the merge " + merge + " books it; a new fault is a new task. When that merge did not finish it, docs/ledger/plan/unbooked.yaml says so first", true, nil
	}
	return "", false, nil
}

func put(m map[string]string, line string) {
	if k, v, ok := strings.Cut(line, ":"); ok {
		m[k] = strings.TrimSpace(v)
	}
}

// command runs one program in dir (empty: here) with more variables of the environment, and gives its standard output.
func command(dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...) // #nosec G204 -- git or the plan's own tool, no shell
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func git(args ...string) (string, error) { return command("", nil, "git", args...) }

// rowsAt reads the rows of the plan at one commit.
func rowsAt(commit string) func() (map[string]map[string]string, error) {
	return func() (map[string]map[string]string, error) {
		file, made, err := planissue.ReadAt(git, commit)
		if err != nil {
			return nil, err
		}
		return planissue.Rows(file, made)
	}
}

// readAt reads files of one commit.
func readAt(commit string) func(string) (string, bool, error) {
	return func(path string) (string, bool, error) {
		listed, err := git("ls-tree", "--full-tree", "--name-only", commit, "--", path)
		if err != nil || strings.TrimSpace(listed) == "" {
			return "", false, err
		}
		text, err := git("show", commit+":"+path)
		return text, err == nil, err
	}
}

// messageOn reads the message of a commit that the history of base holds.
func messageOn(base string) func(string) (string, bool, error) {
	return func(commit string) (string, bool, error) {
		if _, err := git("cat-file", "-e", commit+"^{commit}"); err != nil {
			return "", false, nil // a commit nobody knows takes nothing back
		}
		if _, err := git("merge-base", "--is-ancestor", commit, base); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return "", false, nil
			}
			return "", false, err
		}
		text, err := git("log", "-1", "--format=%B", commit)
		return text, err == nil, err
	}
}

// bookedAt asks scripts/plan.py which tasks the merges up to base have finished, so that there is one rule for it and
// not two. plan.py reads origin/main, and the files beside it in its work tree: it runs in a repository of its own that
// borrows the objects of this one, has base as its origin/main, and holds plan.py and the plan as they are at base.
func bookedAt(base string) func() (map[string]string, error) {
	return func() (booked map[string]string, err error) {
		commit, err := git("rev-parse", "--verify", base+"^{commit}")
		if err != nil {
			return nil, err
		}
		commit = strings.TrimSpace(commit)
		// A shallow checkout does not hold every merge, and the repository that borrows from it would not know that.
		shallow, err := git("rev-parse", "--is-shallow-repository")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(shallow) != "false" {
			return nil, errors.New("this checkout is shallow; the merges on main finish the tasks, so all of them must be here")
		}
		plan := []string{"git", "checkout", "-q", commit, "--", planTool, planFile}
		switch _, made, err := readAt(commit)(rowsDir); { // git refuses a path the commit does not hold
		case err != nil:
			return nil, err
		case made:
			plan = append(plan, rowsDir)
		}
		objects, err := git("rev-parse", "--path-format=absolute", "--git-path", "objects")
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp("", "repair-task-")
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
		env := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strings.TrimSpace(objects)}
		var out string
		for _, step := range [][]string{
			{"git", "init", "-q"},
			{"git", "update-ref", "refs/remotes/origin/main", commit},
			plan,
			{"python3", planTool, "booked", "--no-fetch"},
		} {
			if out, err = command(dir, env, step[0], step[1:]...); err != nil {
				return nil, err
			}
		}
		booked = map[string]string{}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if f := strings.Fields(l); len(f) >= 2 && oneID.MatchString(f[0]) { // <ID> <commit> <time>
				booked[f[0]] = f[1]
			} else if l != "" {
				return nil, fmt.Errorf("%s booked printed a line that is no booking: %q", planTool, l)
			}
		}
		return booked, nil
	}
}

// cameToMain gives the time of the commit that brought this guard to main; ok is false while main does not hold it.
func cameToMain(base string) (at time.Time, ok bool, err error) {
	if _, held, err := readAt(base)(self); err != nil || !held {
		return at, false, err
	}
	out, err := git("log", "--first-parent", "-m", "--no-renames", "--diff-filter=A", "--format=%ct", "-1", base, "--", ":(top)"+self)
	if err != nil {
		return at, false, err
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return at, false, fmt.Errorf("the commit that added %s is not in the history of %s", self, base)
	}
	return time.Unix(seconds, 0).UTC(), true, nil
}

// older says why a pull request opened at this time is not refused; it is empty when it is judged.
func older(opened, base string) (string, error) {
	if opened == "" {
		return "", nil
	}
	at, err := time.Parse(time.RFC3339, opened)
	if err != nil {
		return "", fmt.Errorf("-opened: %w", err)
	}
	came, ok, err := cameToMain(base)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "this guard is not on main yet", nil
	case at.Before(came):
		return fmt.Sprintf("it was opened at %s, before this guard came to main at %s", at.UTC().Format(time.RFC3339), came.Format(time.RFC3339)), nil
	}
	return "", nil
}

func run(args []string, out io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(out, "repair-task: could not judge:", err)
		return 2
	}
	fs := flag.NewFlagSet("repair-task", flag.ContinueOnError)
	fs.SetOutput(out)
	base := fs.String("base", "", "the commit of main the pull request is judged against")
	head := fs.String("head", "", "the head commit of the pull request")
	bodyFile := fs.String("body-file", "", "the file with the body of the pull request")
	branch := fs.String("branch", "", "the branch of the pull request")
	author := fs.String("author", "", "the login that opened the pull request")
	opened := fs.String("opened", "", "the time the pull request was opened; without it the pull request is judged whatever its age")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *head == "" || *bodyFile == "" {
		return fail(errors.New("-base, -head and -body-file are required"))
	}
	body, err := os.ReadFile(*bodyFile)
	if err != nil {
		return fail(err)
	}
	changed, err := git("-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", *base+"..."+*head)
	if err != nil {
		return fail(err)
	}
	spared, err := older(*opened, *base)
	if err != nil {
		return fail(err)
	}
	p := pullRequest{body: string(body), branch: *branch, author: *author, changed: strings.FieldsFunc(changed, func(r rune) bool { return r == '\n' }),
		read: readAt(*base), rows: rowsAt(*base), booked: bookedAt(*base), message: messageOn(*base)}
	refused, as, err := p.judge()
	if err != nil {
		return fail(err)
	}
	if len(refused) == 0 {
		_, _ = fmt.Fprintln(out, "repair-task: passes:", as)
		return 0
	}
	word := "refused:"
	if spared != "" {
		word = "would refuse:"
	}
	for _, r := range refused {
		_, _ = fmt.Fprintln(out, "repair-task:", word, r)
	}
	if spared != "" {
		_, _ = fmt.Fprintln(out, "repair-task: passes:", spared)
		return 0
	}
	_, _ = fmt.Fprintln(out, "A repair is a task of the plan (docs/PROTOCOL.md 11.4, Repairs). Open an issue with the form \"New task\": its row comes to main without "+
		"a pull request, and the identifier then stands in front of the title of the issue. The line 'Repair-Task: <ID>' in this body names it; the next round of checks reads the body again.\n"+
		"A pull request that takes a merge back holds the line 'This reverts commit <commit>' and may name the tasks of that merge.")
	return 1
}

func main() { os.Exit(run(os.Args[1:], os.Stdout)) }
