// Command tree-guards-run runs the job tree-guards of .github/workflows/tree-guards.yaml before a push, as the
// check round runs it for a pull request, so that a developer learns first what the job will say (FND-614).
//
// It takes the base commit and the text of the pull request. In a temporary clone it checks the base out and merges
// HEAD into it: HEAD^1 is then the base, which the steps that only a pull request starts compare with. It reads the
// steps from the workflow of that merge, never from a list of its own, and runs them in their order with the event
// pull_request, each with the shell of the runner. The work tree of the caller is not changed.
//
// A step it does not run is named with the reason: an action that sets up a tool (the tool of this machine is used,
// the reason gives its version and the one the workflow asks for), a condition that is false for a pull request, or
// a form this reader does not know. The last line counts: run plus left out is the number of steps of the job.
//
// Only commits are judged, because only commits are pushed: it says so when the work tree holds more than HEAD.
//
// Usage: go run ./cmd/tree-guards-run -base <commit> -body-file <file>
// Exit codes: 0 no step is red, 1 a step is red, 2 the run could not judge.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	workflowFile = ".github/workflows/tree-guards.yaml"
	bodyExpr     = "${{ github.event.pull_request.body }}"
	redLines     = 40 // of the output of a red step
)

// conditions are the conditions the workflow uses, with their value for a pull request whose run is not cancelled.
// A step with another one is left out by name, and the test over the real workflow is red until it stands here.
var conditions = map[string]bool{
	"":                    true,
	"${{ !cancelled() }}": true,
	"${{ !cancelled() && (github.event_name == 'pull_request' || github.event_name == 'merge_group') }}": true,
	"${{ !cancelled() && github.event_name != 'workflow_dispatch' }}":                                    true,
	"${{ !cancelled() && github.event_name == 'push' }}":                                                 false,
	"${{ !cancelled() && github.event_name == 'workflow_dispatch' }}":                                    false,
}

// tools are the actions that set up a tool: the input that names the version, and the command that prints ours.
var tools = map[string]struct {
	input   string
	version []string
}{
	"actions/setup-python": {"python-version", []string{"python3", "--version"}},
	"actions/setup-go":     {"go-version-file", []string{"go", "version"}},
	"azure/setup-helm":     {"version", []string{"helm", "version", "--short"}},
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, out io.Writer) int {
	flags := flag.NewFlagSet("tree-guards-run", flag.ContinueOnError)
	flags.SetOutput(out)
	base := flags.String("base", "", "the commit the pull request goes onto")
	bodyFile := flags.String("body-file", "", "the text of the pull request")
	if flags.Parse(args) != nil {
		return 2
	}
	if *base == "" || *bodyFile == "" || flags.NArg() > 0 {
		say(out, "usage: tree-guards-run -base <commit> -body-file <file>")
		return 2
	}
	red, err := judge(ctx, *base, *bodyFile, out)
	if err != nil {
		say(out, "tree-guards-run: could not judge: %v", err)
		return 2
	}
	if red > 0 {
		return 1
	}
	return 0
}

func say(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format+"\n", args...)
}

// judge runs the job and gives the number of its red steps.
func judge(ctx context.Context, base, bodyFile string, out io.Writer) (int, error) {
	body, err := os.ReadFile(bodyFile) // #nosec G304 -- the file the caller names
	if err != nil {
		return 0, err
	}
	// A Git hook sets these, and they would point the commands in the clone at the repository of the caller.
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(name); err != nil {
			return 0, err
		}
	}
	work, err := os.MkdirTemp("", "tree-guards-run-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	j := &job{ctx: ctx, tree: filepath.Join(work, "tree"), temp: filepath.Join(work, "temp"), body: string(body)}
	if err := os.Mkdir(j.temp, 0o750); err != nil {
		return 0, err
	}
	if err := j.merge(base, out); err != nil {
		return 0, err
	}
	text, err := os.ReadFile(filepath.Join(j.tree, workflowFile))
	if err != nil {
		return 0, err
	}
	steps, err := readSteps(string(text))
	if err != nil {
		return 0, err
	}
	ran, left := 0, 0
	var reds []string
	for _, s := range steps {
		began := time.Now()
		result := j.step(s)
		if ctx.Err() != nil {
			return 0, fmt.Errorf("stopped in the step %q", s.name)
		}
		if result.broken != nil {
			return 0, fmt.Errorf("the step %q: %w", s.name, result.broken)
		}
		if result.leftOut != "" {
			left++
			say(out, "LEFT OUT  %s: %s", s.name, result.leftOut)
			continue
		}
		ran++
		seconds := int(time.Since(began).Seconds())
		if result.err == nil {
			say(out, "ok   %4ds %s", seconds, s.name)
			continue
		}
		reds = append(reds, s.name)
		say(out, "RED  %4ds %s (%v)", seconds, s.name, result.err)
		for _, line := range tail(result.output, redLines) {
			say(out, "    %s", line)
		}
	}
	if ran == 0 {
		return 0, fmt.Errorf("none of the %d steps ran", len(steps))
	}
	for _, name := range reds {
		say(out, "red: %s", name)
	}
	say(out, "tree-guards-run: %d steps of the job: %d run (%d red), %d left out", len(steps), ran, len(reds), left)
	return len(reds), nil
}

func tail(text string, n int) []string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return lines[max(0, len(lines)-n):]
}

// job is one run: the clone with the merge, the folder the steps share, and the text of the pull request.
type job struct {
	ctx     context.Context
	source  string // the repository of the caller
	tree    string
	temp    string
	body    string
	sha     string
	missing string // the folder of a checkout that was left out
}

// result of a step: left out with a reason, or run with its error and output. broken means that this machine cannot
// do what the step does, which says nothing about the pull request.
type result struct {
	leftOut string
	err     error
	output  string
	broken  error
}

// git runs one Git command and gives its output without the last newline.
func (j *job) git(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(j.ctx, "git", args...)
	cmd.Dir = dir
	text, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(text)))
	}
	return strings.TrimSpace(string(text)), nil
}

// clone puts one commit of the caller's repository into a folder, without a copy of the objects.
func (j *job) clone(commit, dir string) error {
	if _, err := j.git("", "clone", "-q", "--shared", "--no-checkout", j.source, dir); err != nil {
		return err
	}
	_, err := j.git(dir, "checkout", "-q", "--detach", commit)
	return err
}

// merge makes the tree the check round judges: the base with HEAD merged into it.
func (j *job) merge(base string, out io.Writer) error {
	var err error
	if j.source, err = j.git("", "rev-parse", "--show-toplevel"); err != nil {
		return err
	}
	baseSHA, err := j.git(j.source, "rev-parse", "--verify", base+"^{commit}")
	if err != nil {
		return err
	}
	head, err := j.git(j.source, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	changed, err := j.git(j.source, "status", "--porcelain")
	if err != nil {
		return err
	}
	if changed != "" {
		say(out, "NOTE: the work tree holds files that are not committed; only the commit %s is judged:\n%s", head, changed)
	}
	if err := j.clone(baseSHA, j.tree); err != nil {
		return err
	}
	if _, err := j.git(j.tree, "update-ref", "refs/remotes/origin/main", baseSHA); err != nil {
		return err
	}
	if _, err := j.git(j.tree, "-c", "user.name=tree-guards-run", "-c", "user.email=tree-guards-run@localhost",
		"-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "Merge "+head+" into "+baseSHA, head); err != nil {
		return fmt.Errorf("HEAD does not merge into the base: %w", err)
	}
	if j.sha, err = j.git(j.tree, "rev-parse", "HEAD"); err != nil {
		return err
	}
	if j.sha == baseSHA {
		return fmt.Errorf("the base %s already holds HEAD: there is nothing to judge", baseSHA)
	}
	return nil
}

// step runs one step, or says why it is left out.
func (j *job) step(s step) result {
	runs, known := conditions[s.condition]
	switch {
	case s.unknown != "":
		return result{leftOut: "this run cannot read its key " + s.unknown}
	case !known:
		return result{leftOut: "this run does not know its condition " + s.condition}
	case !runs:
		return result{leftOut: "its condition is false for a pull request"}
	case s.uses != "":
		return j.action(s)
	case j.missing != "" && strings.Contains(s.run, j.missing):
		return result{leftOut: "it reads the folder " + j.missing + ", whose step was left out"}
	case strings.Contains(s.run, "${{"):
		return result{leftOut: "this run does not know the expression in its command"}
	}
	// What a step installs with pip lands in the temporary folder, never in the Python of this machine.
	python := filepath.Join(j.temp, "python")
	env := append(os.Environ(), "PIP_TARGET="+python, "PYTHONPATH="+python, "CI=true", "GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=pull_request", "GITHUB_BASE_REF=main",
		"GITHUB_SHA="+j.sha, "GITHUB_WORKSPACE="+j.tree, "RUNNER_TEMP="+j.temp, "RUNNER_OS=Linux")
	for _, kv := range s.env {
		value := strings.ReplaceAll(kv[1], bodyExpr, j.body)
		if kv[1] != bodyExpr && strings.Contains(kv[1], "${{") {
			return result{leftOut: "this run does not know the expression in its variable " + kv[0]}
		}
		env = append(env, kv[0]+"="+value)
	}
	cmd := exec.CommandContext(j.ctx, "bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", s.run) // #nosec G204 -- a step of the workflow of the caller's own commit
	cmd.Dir, cmd.Env = j.tree, env
	cmd.WaitDelay = 10 * time.Second // a process the step leaves behind does not hold the run
	text, err := cmd.CombinedOutput()
	return result{err: err, output: string(text)}
}

// action does what an action of the workflow does where this machine can, and gives the reason where it does not.
func (j *job) action(s step) result {
	name, _, _ := strings.Cut(s.uses, "@")
	if tool, ok := tools[name]; ok {
		text, err := exec.CommandContext(j.ctx, tool.version[0], tool.version[1:]...).Output() // #nosec G204 -- a fixed command of the table tools
		if err != nil {
			return result{broken: fmt.Errorf("this machine has no %s that runs: %w", tool.version[0], err)}
		}
		return result{leftOut: fmt.Sprintf("the workflow sets up %s, this machine's own is used: %s",
			s.with[tool.input], strings.TrimSpace(string(text)))}
	}
	if name != "actions/checkout" {
		return result{leftOut: "this run does not know the action " + name}
	}
	ref, path := s.with["ref"], s.with["path"]
	if ref == "" && path == "" {
		return result{leftOut: "this run made the merge of HEAD into the base itself"}
	}
	if ref == "" || path == "" {
		return result{leftOut: "this run knows a second checkout only with a commit and a folder"}
	}
	if _, err := j.git(j.source, "cat-file", "-e", ref+"^{commit}"); err != nil {
		j.missing = path
		return result{leftOut: "this repository does not hold the commit " + ref}
	}
	return result{broken: j.clone(ref, filepath.Join(j.tree, path))}
}
