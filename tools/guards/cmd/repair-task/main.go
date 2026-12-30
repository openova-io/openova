// Command repair-task refuses a repair pull request that the plan does not know (docs/PROTOCOL.md 11.4, Repairs).
//
// A repair is a task of docs/ledger/plan.yaml, and its pull request names it in a line "Repair-Task: <ID>".
// The guard fails when the line is missing, or when a line names no open repair task. Several lines may stand
// in one body; each is judged. Open means: a row of the plan that is not dropped, not a standing package
// (repeatable), has no ticket (a package with a ticket goes in with "Work-Package:", behind the scope fence),
// and has no done marker for its ticket_rev. The plan and the markers are read at the base commit, never in
// the pull request, so a branch cannot open its own task.
//
// Every pull request is a repair unless another check already judges it:
//   - its body has a line "Work-Package:", or its branch is wp/<ID> or wrong/<ID>-rev<N>: scripts/plan.py check-pr;
//   - it changes a file of the plan itself: scripts/plan.py check-pr judges it as a plan change;
//   - the dependency bot opened it: its package is FND-910;
//   - it changes the release key and nothing beside its copies and its record: scripts/check-release-key.py.
//
// So a branch with another name is no way around the rule.
//
// Usage: go run ./cmd/repair-task -base <commit> -head <commit> -body-file <file> [-branch <name>] [-author <login>]
// Exit codes: 0 passes, 1 refused, 2 the guard could not judge.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const (
	planFile = "docs/ledger/plan.yaml"
	doneDir  = "docs/ledger/plan/done/"
	bot      = "dependabot[bot]" // BOT of scripts/plan.py
	keyFile  = "keys/release-cosign.pub"
	id       = `[A-Z]{3}-(?:[0-9]{3}|S[0-9])` // ID_RE of scripts/plan.py
)

var (
	workPackage = regexp.MustCompile(`(?m)^Work-Package:[ \t]*\S+[ \t\r]*$`)
	repairTask  = regexp.MustCompile(`(?m)^Repair-Task:([^\n]*)$`)
	oneID       = regexp.MustCompile(`^` + id + `$`)
	wpBranch    = regexp.MustCompile(`^(?:wp/` + id + `|wrong/` + id + `-rev[0-9]+)$`)
	// planOwn is PLAN_OWN of scripts/plan.py: a change of one of these is judged there as a plan change.
	planOwn = regexp.MustCompile(`^(?:docs/ledger/(?:plan|gates|stability)\.yaml|docs/ledger/plan/.+|scripts/(?:plan|acceptance-gate)\.py)$`)
	// rotation is every file a rotation of the release key changes (docs/RUNBOOKS.md).
	rotation = map[string]bool{
		keyFile: true,
		"platform/kyverno-policies/chart/files/release-cosign.pub": true,
		"infra/providers/aws/node-image/release-cosign.pub":        true,
		"docs/SECURITY.md": true,
	}
)

// pullRequest is what the guard judges. read gives a file of the base commit; ok is false when it is not there.
type pullRequest struct {
	body, branch, author string
	changed              []string
	read                 func(path string) (text string, ok bool, err error)
}

// elsewhere names the check that judges a pull request without a line Repair-Task, or is empty for a repair.
func (p pullRequest) elsewhere() string {
	if p.author == bot {
		return "a pull request of the dependency bot"
	}
	key, only := false, true
	for _, f := range p.changed {
		if planOwn.MatchString(f) {
			return "a plan change, judged by scripts/plan.py check-pr"
		}
		key = key || f == keyFile
		only = only && rotation[f]
	}
	if key && only {
		return "a rotation of the release key, judged by scripts/check-release-key.py"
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
	plan, ok, err := p.read(planFile)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", fmt.Errorf("%s is not in the base commit", planFile)
	}
	var tasks []string
	for _, l := range lines {
		task := strings.TrimSpace(l[1])
		tasks = append(tasks, task)
		if !oneID.MatchString(task) {
			refused = append(refused, fmt.Sprintf("the line 'Repair-Task:' holds %q, not one ID; write one line for each task", task))
			continue
		}
		why, err := p.closed(plan, task)
		if err != nil {
			return nil, "", err
		}
		if why != "" {
			refused = append(refused, task+" "+why)
		}
	}
	return refused, "a repair, task " + strings.Join(tasks, ", "), nil
}

// closed says why a task is not an open repair task of the plan; it is empty for an open one.
func (p pullRequest) closed(plan, task string) (string, error) {
	row := fields(plan, task)
	if row == nil {
		return "is not a task of the plan on main", nil
	}
	rev, err := strconv.Atoi(row["ticket_rev"])
	if err != nil || row["dropped"] == "" || row["repeatable"] == "" {
		return "", fmt.Errorf("%s: the row of %s has no readable ticket_rev, dropped or repeatable", planFile, task)
	}
	switch {
	case row["dropped"] != "false":
		return "is dropped from the plan", nil
	case row["repeatable"] != "false":
		return "is a standing package, not the task of one fault", nil
	case rev > 0:
		return "is a package with a ticket: its pull request carries 'Work-Package: " + task + "'", nil
	}
	marker, ok, err := p.read(doneDir + task + ".yaml")
	if err != nil {
		return "", err
	}
	if ok {
		done := map[string]string{}
		for _, l := range strings.Split(marker, "\n") {
			put(done, l)
		}
		if done["id"] == task && done["ticket_rev"] == row["ticket_rev"] {
			return "is done: its marker is on main; a new fault is a new task", nil
		}
	}
	return "", nil
}

// fields reads the plain "key: value" lines of one row of the plan's list packages, nil when there is no such row.
// The module is standard library only; the plan writes each row as "- id: <ID>" with its keys two spaces in.
func fields(plan, task string) map[string]string {
	var row map[string]string
	inside := false
	for _, l := range strings.Split(plan, "\n") {
		l = strings.TrimRight(l, " \r")
		switch {
		case !inside:
			inside = l == "packages:"
		case l == "- id: "+task:
			row = map[string]string{}
		case row != nil && l != "" && l[0] != ' ':
			return row
		case row != nil && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   "):
			put(row, l[2:])
		}
	}
	return row
}

func put(m map[string]string, line string) {
	if k, v, ok := strings.Cut(line, ":"); ok {
		m[k] = strings.TrimSpace(v)
	}
}

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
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
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *head == "" || *bodyFile == "" {
		return fail(fmt.Errorf("-base, -head and -body-file are required"))
	}
	body, err := os.ReadFile(*bodyFile)
	if err != nil {
		return fail(err)
	}
	changed, err := git("-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", *base+"..."+*head)
	if err != nil {
		return fail(err)
	}
	p := pullRequest{body: string(body), branch: *branch, author: *author, changed: strings.Split(strings.TrimSpace(changed), "\n"), read: readAt(*base)}
	refused, as, err := p.judge()
	if err != nil {
		return fail(err)
	}
	if len(refused) == 0 {
		_, _ = fmt.Fprintln(out, "repair-task: passes:", as)
		return 0
	}
	for _, r := range refused {
		_, _ = fmt.Fprintln(out, "repair-task: refused:", r)
	}
	_, _ = fmt.Fprintln(out, "A repair is a task of the plan (docs/PROTOCOL.md 11.4, Repairs). Write the task into "+planFile+
		" in a pull request with 'Work-Package: PLAN'; when it is on main, the line 'Repair-Task: <ID>' in this body names it and the check is run again.")
	return 1
}

func main() { os.Exit(run(os.Args[1:], os.Stdout)) }
