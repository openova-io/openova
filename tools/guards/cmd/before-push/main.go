// Command before-push runs the guards of a pull request before the push, as the check round will: the jobs
// pull-request-guards and tree-guards, with the steps that only a pull request starts (FND-614).
//
// It takes the base, the text and the title of the pull request. In a temporary clone it checks the base out and
// merges HEAD into it: HEAD^1 is then the base, which the ratchets compare with. It reads the steps of each job from
// the workflow of that merge, never from a list of its own, and runs them in their order with the event pull_request,
// so the tools the workflow downloads and the commits it checks out are there too. The work tree of the caller is
// only read. The guards of the tree are one step of tree-guards, cmd/run-all, which prints its own steps.
//
// It needs no container runtime and no root. A step it does not run is named with the reason: an action that sets up a
// tool (the tool of this machine is used, the reason gives its version and the one the workflow asks for), or a
// condition that is false for a pull request. A step in a form this reader does not know is NOT JUDGED, and the run is
// not green. The last line of a job counts: run, left out and not judged are the steps of the job.
//
// Only commits are judged, because only commits are pushed: it says so when the work tree holds more than HEAD.
//
// Usage: go run ./cmd/before-push -body-file <file> [-base origin/main] [-title <text>] [-labels <a>,<b>] [-job <job>,...]
// Exit codes: 0 no step is red, 1 a step is red, 2 the run could not judge, or not every step. `go run` makes a 2 a 1;
// the last line of the output names the code.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// jobNames are the jobs of the guards, the shorter one first. The workflow of a job has its name.
var jobNames = []string{"pull-request-guards", "tree-guards"}

func workflowFile(job string) string { return ".github/workflows/" + job + ".yaml" }

// conditions are the conditions the workflows use, with their value for a pull request whose run is not cancelled. The
// test over the real workflows is red when one is not here. A step without a condition runs while no step before it
// is red.
var conditions = map[string]bool{
	"${{ !cancelled() }}": true,
	"${{ !cancelled() && github.event_name == 'pull_request' }}": true,
	"${{ !cancelled() && github.event_name == 'merge_group' }}":  false,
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

func say(out io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }

func run(ctx context.Context, args []string, out io.Writer) int {
	flags := flag.NewFlagSet("before-push", flag.ContinueOnError)
	flags.SetOutput(out)
	base := flags.String("base", "origin/main", "the commit the pull request goes onto")
	bodyFile := flags.String("body-file", "", "the file with the text of the pull request")
	title := flags.String("title", "", "the title of the pull request (default: the subject of HEAD)")
	labels := flags.String("labels", "", "the labels of the pull request, separated by commas")
	only := flags.String("job", strings.Join(jobNames, ","), "the jobs to run, separated by commas")
	if flags.Parse(args) != nil {
		return 2
	}
	jobs := strings.Split(*only, ",")
	unknown := slices.ContainsFunc(jobs, func(j string) bool { return !slices.Contains(jobNames, j) })
	if *base == "" || *bodyFile == "" || flags.NArg() > 0 || unknown {
		say(out, "usage: before-push -body-file <file> [-base origin/main] [-title <text>] [-labels <a>,<b>] [-job %s]", strings.Join(jobNames, ","))
		return 2
	}
	body, err := os.ReadFile(*bodyFile) // #nosec G304 -- the file the caller names
	if err != nil {
		say(out, "before-push: %v", err)
		return 2
	}
	p := pull{ctx: ctx, out: out, values: pullValues(*title, strings.TrimRight(string(body), "\n"), *labels)}
	return p.judge(*base, jobs)
}

// pullValues are the values of a pull request that is not open yet, by the expression that reads them.
func pullValues(title, body, labels string) map[string]string {
	return map[string]string{
		"github.event.pull_request.title":                    title,
		"github.event.pull_request.body":                     body,
		"github.event.pull_request.number":                   "0", // it has none yet
		"join(github.event.pull_request.labels.*.name, ',')": labels,
		"github.event.merge_group.base_sha":                  "",
	}
}

// pull is the pull request that is judged.
type pull struct {
	ctx        context.Context
	out        io.Writer
	source     string // the repository of the caller
	base, head string
	values     map[string]string // of the expressions
	work       string            // the folder of this run
}

func (p *pull) judge(base string, jobs []string) int {
	fail := func(err error) int {
		say(p.out, "before-push: could not judge: %v", err)
		return 2
	}
	// A Git hook sets these, and they would point the commands in the clone at the repository of the caller.
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(name); err != nil {
			return fail(err)
		}
	}
	if err := p.read(base); err != nil {
		return fail(err)
	}
	work, err := os.MkdirTemp("", "before-push-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(work) }()
	p.work = work
	code := 0
	var last []string
	for _, name := range jobs {
		j := job{pull: p, name: name, tree: filepath.Join(work, name, "tree"), temp: filepath.Join(work, name, "temp")}
		if err := j.run(); err != nil {
			return fail(fmt.Errorf("%s: %w", name, err))
		}
		last = append(last, j.lines...)
		switch {
		case j.red > 0:
			code = 1
		case j.unread > 0 && code == 0:
			code = 2
		}
	}
	for _, name := range jobNames {
		if !slices.Contains(jobs, name) {
			last = append(last, name+": this job did not run (-job)")
		}
	}
	say(p.out, "\n%s\nexit code %d", strings.Join(last, "\n"), code)
	return code
}

// read finds the base and the head.
func (p *pull) read(base string) (err error) {
	if p.source, err = p.git("", "rev-parse", "--show-toplevel"); err != nil {
		return err
	}
	if p.base, err = p.git(p.source, "rev-parse", "--verify", base+"^{commit}"); err != nil {
		return err
	}
	if p.head, err = p.git(p.source, "rev-parse", "HEAD"); err != nil {
		return err
	}
	changed, err := p.git(p.source, "status", "--porcelain")
	if err != nil {
		return err
	}
	if changed != "" {
		files := strings.Split(changed, "\n")
		say(p.out, "NOTE: the work tree holds %d changes that are not committed; only the commit %s is judged:\n%s",
			len(files), p.head, strings.Join(files[:min(10, len(files))], "\n"))
	}
	if p.values["github.event.pull_request.title"] == "" {
		subject, err := p.git(p.source, "log", "-1", "--format=%s", p.head)
		if err != nil {
			return err
		}
		p.values["github.event.pull_request.title"] = subject
	}
	say(p.out, "judged: %s merged into the base %s (%s)", p.head, p.base, base)
	p.values["github.event.pull_request.base.sha"] = p.base
	p.values["github.event.pull_request.head.sha"] = p.head
	return nil
}

// git runs one Git command and gives its output without the last newline.
func (p *pull) git(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(p.ctx, "git", args...) // #nosec G204 -- git with this command's own arguments
	cmd.Dir = dir
	text, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(text)))
	}
	return strings.TrimSpace(string(text)), nil
}

// clone puts one commit of the caller's repository into a folder, without a copy of the objects.
func (p *pull) clone(commit, dir string) error {
	if _, err := p.git("", "clone", "-q", "--shared", "--no-checkout", p.source, dir); err != nil {
		return err
	}
	_, err := p.git(dir, "checkout", "-q", "--detach", commit)
	return err
}

// merge makes the tree the check round judges: the base with HEAD merged into it. It gives the merge commit.
func (p *pull) merge(dir string) (string, error) {
	if err := p.clone(p.base, dir); err != nil {
		return "", err
	}
	if _, err := p.git(dir, "update-ref", "refs/remotes/origin/main", p.base); err != nil {
		return "", err
	}
	if _, err := p.git(dir, "-c", "user.name=before-push", "-c", "user.email=before-push@localhost",
		"-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "Merge "+p.head+" into "+p.base, p.head); err != nil {
		return "", fmt.Errorf("HEAD does not merge into the base: %w", err)
	}
	sha, err := p.git(dir, "rev-parse", "HEAD")
	if err == nil && sha == p.base {
		err = fmt.Errorf("the base %s already holds HEAD: there is nothing to judge", p.base)
	}
	return sha, err
}

// job is one job: its own clone with the merge and its own folder for what its steps share.
type job struct {
	*pull
	name, tree, temp string
	values           map[string]string
	red, unread      int
	lines            []string // the end of the output: what was not green, and the count
}

func (j *job) run() error {
	if err := os.MkdirAll(j.temp, 0o700); err != nil {
		return err
	}
	sha, err := j.merge(j.tree)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(filepath.Join(j.tree, workflowFile(j.name)))
	if err != nil {
		return err
	}
	steps, err := readSteps(workflowFile(j.name), string(text))
	if err != nil {
		return err
	}
	j.values = map[string]string{"github.sha": sha}
	for k, v := range j.pull.values {
		j.values[k] = v
	}
	ran, left := 0, 0
	for _, s := range steps {
		name, err := expand(s.name, j.values)
		if err != nil {
			name = s.name
		}
		say(j.out, "\n==== %s | %s", j.name, name)
		began := time.Now()
		reason := ""
		if err == nil {
			reason, err = j.step(s)
		}
		took := time.Since(began).Seconds()
		if j.ctx.Err() != nil {
			return fmt.Errorf("stopped in the step %q", name)
		}
		var exit *exec.ExitError
		word := "ok"
		switch {
		case reason != "":
			left++
			line := fmt.Sprintf("LEFT OUT  %s | %s: %s", j.name, name, reason)
			j.lines = append(j.lines, line)
			say(j.out, "%s", line)
			continue
		case errors.As(err, &exit):
			word = "RED"
		case err != nil:
			j.unread++
			line := fmt.Sprintf("NOT JUDGED  %s | %s: %v", j.name, name, err)
			j.lines = append(j.lines, line)
			say(j.out, "%s", line)
			continue
		}
		ran++
		if s.id != "" {
			if err := j.outputs(s.id, word == "ok"); err != nil {
				return err
			}
		}
		if word == "RED" && s.goesOn == "true" {
			word = "red, and the job goes on"
		} else if word == "RED" {
			j.red++
			j.lines = append(j.lines, fmt.Sprintf("RED  %s | %s", j.name, name))
		}
		say(j.out, "%s %.1f s  %s | %s", word, took, j.name, name)
	}
	if ran == 0 {
		return fmt.Errorf("none of the %d steps ran", len(steps))
	}
	j.lines = append(j.lines, fmt.Sprintf("%s: %d steps of the job: %d run (%d red), %d left out, %d not judged",
		j.name, len(steps), ran, j.red, left, j.unread))
	return nil
}

func (j *job) outputFile() string { return filepath.Join(j.temp, "github-output") }

// outputs keeps what a step with an id leaves for the later ones.
func (j *job) outputs(id string, green bool) error {
	outcome := map[bool]string{true: "success", false: "failure"}[green]
	j.values["steps."+id+".outcome"] = outcome
	j.values["steps."+id+".outputs.verdict"] = "" // when it ended before it wrote one
	text, err := os.ReadFile(j.outputFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for _, line := range strings.Split(string(text), "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			j.values["steps."+id+".outputs."+name] = value
		}
	}
	return errors.Join(err, os.Remove(j.outputFile()))
}

// step runs one step and gives its error, an *exec.ExitError when it is red. Or it gives the reason why the step is
// left out, or the error that kept it from being judged.
func (j *job) step(s step) (leftOut string, err error) {
	runs, known := conditions[s.condition]
	switch {
	case s.unknown != "":
		return "", fmt.Errorf("this run cannot read its key %s", s.unknown)
	case s.condition == "" && j.red > 0:
		return "a step before it is red, as in the check round", nil
	case s.condition != "" && !known:
		return "", fmt.Errorf("this run does not know its condition %s", s.condition)
	case s.condition != "" && !runs:
		return "its condition is false for a pull request: " + s.condition, nil
	case s.uses != "":
		return j.action(s)
	}
	// What a step installs with pip lands in the temporary folder, never in the Python of this machine.
	python := filepath.Join(j.temp, "python")
	env := append(os.Environ(), "PIP_TARGET="+python, "PYTHONPATH="+python, "CI=true", "GITHUB_ACTIONS=true",
		"GITHUB_EVENT_NAME=pull_request", "GITHUB_BASE_REF=main", "GITHUB_SHA="+j.values["github.sha"],
		"GITHUB_WORKSPACE="+j.tree, "GITHUB_OUTPUT="+j.outputFile(),
		"GITHUB_STEP_SUMMARY="+filepath.Join(j.temp, "github-summary"), "RUNNER_TEMP="+j.temp, "RUNNER_OS=Linux")
	for _, kv := range s.env {
		value, err := expand(kv[1], j.values)
		if err != nil {
			return "", err
		}
		env = append(env, kv[0]+"="+value)
	}
	script, err := expand(s.run, j.values)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(j.ctx, "bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script) // #nosec G204 -- a step of the workflow of the caller's own commit
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = j.tree, env, j.out, j.out
	// The whole group is asked to end, so run-all ends its own steps and removes its folder.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	return "", cmd.Run()
}

// action does what an action of the workflow does where this machine can, and gives the reason where it does not.
func (j *job) action(s step) (leftOut string, err error) {
	name, _, _ := strings.Cut(s.uses, "@")
	if tool, ok := tools[name]; ok {
		text, err := exec.CommandContext(j.ctx, tool.version[0], tool.version[1:]...).Output() // #nosec G204 -- a fixed command of the table tools
		if err != nil {
			return "", fmt.Errorf("this machine has no %s that runs: %v", tool.version[0], err)
		}
		return fmt.Sprintf("the workflow sets up %s, this machine's own is used: %s",
			s.with[tool.input], strings.TrimSpace(string(text))), nil
	}
	ref, path := s.with["ref"], s.with["path"]
	switch {
	case name != "actions/checkout":
		return "", fmt.Errorf("this run does not know the action %s", name)
	case ref == "" && path == "":
		return "this run made the merge of HEAD into the base itself", nil
	case ref == "" || path == "":
		return "", errors.New("this run knows a second checkout only with a commit and a folder")
	}
	if err := j.clone(ref, filepath.Join(j.tree, path)); err != nil {
		return "", fmt.Errorf("this repository does not give the commit: %v", err)
	}
	return "", nil
}
