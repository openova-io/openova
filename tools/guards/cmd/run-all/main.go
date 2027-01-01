// Command run-all runs every guard of the tree, many at a time (FND-673). It is the
// one step of the job tree-guards (.github/workflows/tree-guards.yaml) that judges.
//
// The guards are found from the tree, so a new guard touches no line another change
// touches. One file describes one guard, tools/guards/manifests/<name>.json. The steps of
// a guard whose name is a folder of cmd/ run in tools/guards; those of any other, a guard
// of scripts/ or of another module, run in the root of the checkout. The built commands
// are on PATH.
//
// Every folder of cmd/ has a manifest. One whose command does not run here says
// why in "elsewhere" instead of steps. The tests need no entry: every folder of cmd/
// and internal/ with a _test.go file gets one `go test -count=1 -json`. Go ends a test that
// hangs at -limit, and run-all names it from the events (testLog); the step has five minutes
// more, for the compile. The fields:
//
//	holds   what the guard holds, one sentence
//	steps   name   what the step shows, unique within the guard
//	        run    the lines of a script, run by `bash -e`
//	        env    variables of the step ($NAME in a value is replaced)
//	        events the events the step runs on (default: pull_request, merge_group, push)
//	        after  steps ("<guard> | <name>") that must have ended, green or red
//	        tree   the name of a private copy of the checkout, see below
//	test    env, after and tree for the `go test` of the folder
//
// The order. Steps run at the same time, as many as there are processors, and nothing
// may write into the checkout. A step that does (a build of chart dependencies fills
// charts/, a probe changes a template) names a tree: run-all copies the checkout once
// for each name, and the steps that name it work in that copy. A step that needs what
// another one writes names it in after. That is the whole serial part of the round.
//
// As many steps run at the same time as the job may use processors: the GOMAXPROCS of its
// environment, which the repository's own runner sets with the bound of a job, else the
// processors of the machine. -jobs says another number.
//
// It names each step the event leaves out, builds the commands of the module once and prints a line for each step that ends,
// then the whole output of each red step, then the lines of green steps that begin with
// `slack` or `warning`, then one line `RED: <guard> | <guard>`. In a workflow it writes that
// line to the output `verdict`, which names the last step of the job, and the lines of the
// green steps to the summary of the job.
//
// The workflow sets up tools and runs this command, nothing else. It is held against
// workflow.txt beside this file; only comments, versions and hashes may differ. A step, an
// argument or a variable of a guard that comes back into it, by a merge say, stops the round.
//
// Before a push run cmd/before-push: it gives this command the base, the text of the pull
// request and the tools of the workflow. By hand without them some steps are red for want
// of a tool, and the ratchets compare with the commit before HEAD.
//
// Usage: cd tools/guards && go run ./cmd/run-all [-list] [-only <guard>,...] [-jobs N]
// Exit codes: 0 every step is green, 1 one is red, 2 a manifest is wrong or nothing runs.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	module      = "tools/guards"
	manifestDir = module + "/manifests"
	workflow    = ".github/workflows/tree-guards.yaml"
	// buildName is the guard a command that does not compile is reported under.
	buildName = "go-build"
	// compileTime is what the step of a test has beyond the limit of the test, so that Go,
	// which ends the test alone, ends it and not the round, which ends all of the step.
	compileTime = 5 * time.Minute
)

// workflowText is the workflow as bare gives it.
//
//go:embed workflow.txt
var workflowText string

var (
	events       = []string{"pull_request", "merge_group", "push", "workflow_dispatch"}
	normalEvents = events[:3]
	nameRe       = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	// markedRe is a line of a green step that is shown: "slack ...", "<guard>: slack ...",
	// "WARNING: ...", "::warning ...".
	markedRe = regexp.MustCompile(`(?i)^\s*([a-z0-9-]+: )?(slack |(::)?warn(ing)?\b)`)
	// requiredRe is a test that skips without its tools unless a variable says "required".
	requiredRe = regexp.MustCompile(`Getenv\("([A-Z0-9_]+)"\) [!=]= "required"`)
	versionRe  = regexp.MustCompile(`\b[0-9a-f]{40}([0-9a-f]{24})?\b|\bv?[0-9]+\.[0-9]+(\.[0-9]+)?\b`)
	commentRe  = regexp.MustCompile(`(^|\s+)#.*$`)
	// frameRe is a line `go test -json` prints about a test that is not red.
	frameRe = regexp.MustCompile(`^=== (RUN|PAUSE|CONT|NAME) |^\s*--- (PASS|SKIP): `)
)

// place is what a step and the tests of a folder share.
type place struct {
	Env   map[string]string `json:"env"`
	After []string          `json:"after"`
	Tree  string            `json:"tree"`
}

type stepFile struct {
	place
	Name   string   `json:"name"`
	Run    []string `json:"run"`
	Events []string `json:"events"`
}

type manifest struct {
	Holds     string     `json:"holds"`
	Elsewhere string     `json:"elsewhere"`
	Steps     []stepFile `json:"steps"`
	Test      *place     `json:"test"`
}

// step is one command of the round.
type step struct {
	place
	guard, name string
	dir         string // under the root of its tree
	script      string
	limit       time.Duration // the step is ended after it
	events      []string
	order       int
	tests       bool // its output is events, see testLog

	started bool
	ended   chan struct{}
	red     bool
	took    time.Duration
	log     string
}

func (s *step) id() string { return s.guard + " | " + s.name }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func run(ctx context.Context, args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("run-all", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the root of the checkout (default: the top of the Git tree of the working folder)")
	list := flags.Bool("list", false, "print each guard and what it holds, run nothing")
	only := flags.String("only", "", "run only these guards (and what they wait for), separated by commas")
	// Not NumCPU: it counts the machine's processors, whatever share of them the job gets.
	jobs := flags.Int("jobs", runtime.GOMAXPROCS(0), "how many steps run at the same time (default: $GOMAXPROCS, else the processors of the machine)")
	limit := flags.Duration("limit", 15*time.Minute, "a check or a test that takes longer is ended and red")
	event := flags.String("event", os.Getenv("GITHUB_EVENT_NAME"), "the event of the round (default: $GITHUB_EVENT_NAME, else pull_request)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 || *jobs < 1 {
		say(errw, "run-all: usage: run-all [-list] [-only <guard>,...] [-jobs N]\n")
		return 2
	}
	if *event == "" {
		*event = "pull_request"
	}
	if *root == "" {
		git := exec.Command("git", "rev-parse", "--show-toplevel")
		git.Stderr = errw
		top, err := git.Output()
		if err != nil {
			say(errw, "run-all: cannot find the root of the checkout: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	steps, holds, err := load(*root, *limit)
	if err == nil && *only != "" {
		steps, err = choose(steps, strings.Split(*only, ","))
	}
	if err != nil {
		say(errw, "run-all: %v\n", err)
		return 2
	}
	if *list {
		for _, name := range sortedKeys(holds) {
			say(out, "%s: %s\n", name, holds[name])
		}
		return 0
	}
	all := steps
	steps = onEvent(steps, *event)
	for _, s := range all {
		if !slices.Contains(s.events, *event) {
			say(out, "LEFT OUT  %s: it runs on %s, not on %s\n", s.id(), strings.Join(s.events, ", "), *event)
		}
	}
	say(out, "%d steps: %d run on %s, %d left out\n", len(all), len(steps), *event, len(all)-len(steps))
	if len(steps) == 0 {
		say(errw, "run-all: no step runs on the event %q\n", *event)
		return 2
	}
	r := round{root: *root, out: out}
	red, err := r.run(ctx, steps, *jobs)
	if err != nil {
		say(errw, "run-all: %v\n", err)
		return 2
	}
	if f := os.Getenv("GITHUB_STEP_SUMMARY"); f != "" && len(r.marked) > 0 {
		if err := appendLine(f, "Lines of green guards:\n\n```\n"+strings.Join(r.marked, "\n")+"\n```"); err != nil {
			say(errw, "run-all: %v\n", err)
			return 2
		}
	}
	verdict := "every guard is green"
	if len(red) > 0 {
		verdict = "RED: " + strings.Join(red, " | ")
	}
	say(out, "%s\n", verdict)
	if f := os.Getenv("GITHUB_OUTPUT"); f != "" {
		if err := appendLine(f, "verdict="+verdict); err != nil {
			say(errw, "run-all: %v\n", err)
			return 2
		}
	}
	if len(red) > 0 {
		return 1
	}
	return 0
}

func appendLine(file, line string) error {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- the file the runner names
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	return errors.Join(err, f.Close())
}

// ---- the manifests

// load reads every manifest of the tree and returns the steps, the tests first, and
// what each guard holds. Every fault of every manifest is in the error.
func load(root string, limit time.Duration) ([]*step, map[string]string, error) {
	var steps []*step
	errs := workflowFaults(root)
	holds := map[string]string{}
	add := func(name, dir string, p place, stepName, script string, on []string, limit time.Duration) {
		steps = append(steps, &step{place: p, guard: name, name: stepName, dir: dir, script: script, events: on, limit: limit})
	}

	manifests := map[string]manifest{}
	seen := map[string]bool{} // the folders of cmd/
	read := func(name string) {
		file := manifestDir + "/" + name + ".json"
		m, err := readManifest(filepath.Join(root, file))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file, err))
			return
		}
		if !nameRe.MatchString(name) || name == buildName {
			errs = append(errs, fmt.Errorf("%s: %q is no name of a guard (a-z, 0-9 and single -)", file, name))
		}
		manifests[name] = m
		holds[name] = m.Holds
		if m.Elsewhere != "" {
			holds[name] = strings.TrimSpace(m.Holds + " (does not run here: " + m.Elsewhere + ")")
		}
	}
	for _, group := range []string{"cmd", "internal"} {
		dirs, err := os.ReadDir(filepath.Join(root, module, group))
		if err != nil && group == "cmd" {
			return nil, nil, err
		}
		for _, d := range dirs {
			folder := module + "/" + group + "/" + d.Name()
			if !d.IsDir() {
				continue
			}
			name, test := group+"/"+d.Name(), place{}
			if group == "cmd" {
				name = d.Name()
				seen[name] = true
				read(name)
				if t := manifests[name].Test; t != nil {
					test = *t
				}
				for _, v := range requiredVars(filepath.Join(root, folder)) {
					if _, stated := test.Env[v]; !stated {
						errs = append(errs, fmt.Errorf(`%s/%s.json: its tests skip without their tools unless %s is "required": state it in the env of test ("" when they may skip)`, manifestDir, name, v))
					}
				}
			}
			if hasTests(filepath.Join(root, folder)) {
				add(name, module, test, "tests", "go test -count=1 -json -timeout "+limit.String()+" ./"+group+"/"+d.Name()+"/...\n", normalEvents, limit+compileTime)
				steps[len(steps)-1].tests = true
			} else if manifests[name].Test != nil {
				errs = append(errs, fmt.Errorf("%s/%s.json: test is given and %s has no _test.go file", manifestDir, name, folder))
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(root, manifestDir, "*"))
	for _, f := range files {
		base := filepath.Base(f)
		name, isJSON := strings.CutSuffix(base, ".json")
		if !isJSON {
			errs = append(errs, fmt.Errorf("%s/%s: not a .json file", manifestDir, base))
			continue
		}
		if _, command := seen[name]; command {
			continue
		}
		read(name)
		if m := manifests[name]; m.Test != nil || m.Elsewhere != "" {
			errs = append(errs, fmt.Errorf("%s/%s: test and elsewhere belong to a guard with a folder in cmd/", manifestDir, base))
		}
	}
	for _, name := range sortedKeys(manifests) {
		dir := "."
		if seen[name] {
			dir = module
		}
		for _, s := range manifests[name].Steps {
			on := s.Events
			if len(on) == 0 {
				on = normalEvents
			}
			add(name, dir, s.place, s.Name, strings.Join(s.Run, "\n")+"\n", on, limit)
		}
	}
	for i, s := range steps {
		s.order, s.ended = i, make(chan struct{})
	}
	errs = append(errs, checkSteps(steps)...)
	return steps, holds, errors.Join(errs...)
}

// workflowFaults returns each line of the workflow that workflow.txt does not have, and
// each one that is missing.
func workflowFaults(root string) []error {
	b, err := os.ReadFile(filepath.Join(root, workflow)) // #nosec G304 -- a file of the tree
	if err != nil {
		return []error{err}
	}
	want := strings.Split(strings.TrimSpace(workflowText), "\n")
	var have []string
	var at []int // the line number of each
	for i, line := range strings.Split(string(b), "\n") {
		if line = bare(line); line != "" {
			have, at = append(have, line), append(at, i+1)
		}
	}
	// same[i][j] is how many lines have[i:] and want[j:] share in order.
	same := make([][]int, len(have)+1)
	for i := range same {
		same[i] = make([]int, len(want)+1)
	}
	for i := len(have) - 1; i >= 0; i-- {
		for j := len(want) - 1; j >= 0; j-- {
			if have[i] == want[j] {
				same[i][j] = same[i+1][j+1] + 1
			} else {
				same[i][j] = max(same[i+1][j], same[i][j+1])
			}
		}
	}
	var errs []error
	for i, j := 0, 0; i < len(have) || j < len(want); {
		switch {
		case i < len(have) && j < len(want) && have[i] == want[j]:
			i, j = i+1, j+1
		case j == len(want) || i < len(have) && same[i+1][j] >= same[i][j+1]:
			errs = append(errs, fmt.Errorf("%s: line %d is no part of the set-up: %s\n\ta step, an argument or a variable of a guard belongs in %s/<guard>.json; a new tool, here and in %s/cmd/run-all/workflow.txt",
				workflow, at[i], strings.TrimSpace(have[i]), manifestDir, module))
			i++
		default:
			errs = append(errs, fmt.Errorf("%s: a line of the set-up is missing: %s", workflow, strings.TrimSpace(want[j])))
			j++
		}
	}
	return errs
}

// bare is a line of the workflow without its comment, its versions and its hashes.
func bare(line string) string {
	return versionRe.ReplaceAllString(strings.TrimRight(commentRe.ReplaceAllString(line, ""), " \t"), "<version>")
}

// requiredVars returns the variables that make the tests of a folder fail, not skip,
// when a tool is missing.
func requiredVars(folder string) []string {
	files, _ := filepath.Glob(filepath.Join(folder, "*_test.go"))
	vars := map[string]bool{}
	for _, f := range files {
		b, _ := os.ReadFile(f) // #nosec G304 -- a test of the tree
		for _, m := range requiredRe.FindAllSubmatch(b, -1) {
			vars[string(m[1])] = true
		}
	}
	return sortedKeys(vars)
}

// hasTests also sees the tests of a folder below, and not the fixtures of testdata.
func hasTests(folder string) bool {
	found := false
	_ = filepath.WalkDir(folder, func(p string, d os.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipAll
		}
		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}
		found = strings.HasSuffix(p, "_test.go")
		return nil
	})
	return found
}

func readManifest(file string) (manifest, error) {
	var m manifest
	b, err := os.ReadFile(file) // #nosec G304 -- a manifest of the tree
	if errors.Is(err, os.ErrNotExist) {
		return m, errors.New(`missing: describe the guard there ({"holds": "...", "steps": [{"name": "...", "run": ["<command>"]}]}), or say why its command does not run here ({"elsewhere": "..."})`)
	}
	if err != nil {
		return m, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("text after the manifest")
	}
	switch {
	case len(m.Steps) == 0 && m.Elsewhere == "":
		return m, errors.New("no steps, and no reason in elsewhere")
	case len(m.Steps) > 0 && m.Elsewhere != "":
		return m, errors.New("steps and elsewhere exclude each other")
	case len(m.Steps) > 0 && m.Holds == "":
		return m, errors.New("holds is empty")
	}
	return m, nil
}

// checkSteps holds the rules between steps: unique names, known events, and an after
// that names a step which runs on every event this one runs on, without a circle.
func checkSteps(steps []*step) []error {
	var errs []error
	byID := map[string]*step{}
	for _, s := range steps {
		if byID[s.id()] != nil {
			errs = append(errs, fmt.Errorf("two steps are named %q", s.id()))
		}
		byID[s.id()] = s
		if s.name == "" || strings.ContainsAny(s.name, "\n") || strings.TrimSpace(s.script) == "" {
			errs = append(errs, fmt.Errorf("%s: a step needs a name of one line and a run", s.guard))
		}
		for _, e := range s.events {
			if !slices.Contains(events, e) {
				errs = append(errs, fmt.Errorf("%s: unknown event %q", s.id(), e))
			}
		}
		if s.Tree != "" && !nameRe.MatchString(s.Tree) {
			errs = append(errs, fmt.Errorf("%s: %q is no name of a tree", s.id(), s.Tree))
		}
	}
	for _, s := range steps {
		for _, a := range s.After {
			first := byID[a]
			if first == nil {
				errs = append(errs, fmt.Errorf("%s: after names no step: %q", s.id(), a))
				continue
			}
			for _, e := range s.events {
				if !slices.Contains(first.events, e) {
					errs = append(errs, fmt.Errorf("%s: runs on %s, and %q, which it waits for, does not", s.id(), e, a))
				}
			}
		}
	}
	state := map[*step]int{}
	var visit func(s *step) bool
	visit = func(s *step) bool {
		if s == nil || state[s] == 2 {
			return true
		}
		if state[s] == 1 {
			return false
		}
		state[s] = 1
		for _, a := range s.After {
			if !visit(byID[a]) {
				return false
			}
		}
		state[s] = 2
		return true
	}
	for _, s := range steps {
		if !visit(s) {
			return append(errs, fmt.Errorf("%s: waits for itself", s.id()))
		}
	}
	return errs
}

func onEvent(steps []*step, event string) []*step {
	var out []*step
	for _, s := range steps {
		if slices.Contains(s.events, event) {
			out = append(out, s)
		}
	}
	return out
}

// choose keeps the steps of the named guards and those they wait for.
func choose(steps []*step, names []string) ([]*step, error) {
	want := map[string]bool{}
	for _, n := range names {
		if !slices.ContainsFunc(steps, func(s *step) bool { return s.guard == n }) {
			return nil, fmt.Errorf("-only: no guard %q", n)
		}
		for _, s := range steps {
			if s.guard == n {
				want[s.id()] = true
			}
		}
	}
	for grown := true; grown; {
		grown = false
		for _, s := range steps {
			for _, a := range s.After {
				if want[s.id()] && !want[a] {
					want[a], grown = true, true
				}
			}
		}
	}
	return slices.DeleteFunc(steps, func(s *step) bool { return !want[s.id()] }), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- the round

type round struct {
	root  string
	out   io.Writer
	work  string            // the folder of this round
	bin   string            // the built commands
	temp  string            // $RUNNER_TEMP of the steps
	trees map[string]string // each named copy of the checkout

	marked []string // the lines of green steps that are shown
}

// run builds the commands, copies the trees, runs the steps and returns the names of
// the red guards, in order.
func (r *round) run(ctx context.Context, steps []*step, jobs int) (red []string, err error) {
	t0 := time.Now()
	if r.work, err = os.MkdirTemp("", "guards-"); err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, removeAll(r.work)) }()
	r.bin = filepath.Join(r.work, "bin")
	r.trees = map[string]string{}
	if err := os.Mkdir(r.bin, 0o700); err != nil {
		return nil, err
	}
	if r.temp = os.Getenv("RUNNER_TEMP"); r.temp == "" { // a run by hand
		r.temp = filepath.Join(r.work, "temp")
		if err := os.Mkdir(r.temp, 0o700); err != nil {
			return nil, err
		}
	}
	for _, s := range steps {
		if s.Tree == "" || r.trees[s.Tree] != "" {
			continue
		}
		to := filepath.Join(r.work, "tree-"+s.Tree)
		copyTree := exec.CommandContext(ctx, "cp", "-a", r.root, to) // #nosec G204 -- two folders
		if b, err := copyTree.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("copy the checkout: %w\n%s", err, b)
		}
		r.trees[s.Tree] = to
	}
	// A command that does not compile leaves no program: its guard is red too, and the
	// others run.
	build := exec.CommandContext(ctx, "go", "build", "-o", r.bin+"/", "./cmd/...") // #nosec G204 -- a folder of this run
	build.Dir = filepath.Join(r.root, module)
	broken, berr := build.CombinedOutput()
	say(r.out, "built the commands of %s in %.0f s; %d steps, %d at a time\n", module, time.Since(t0).Seconds(), len(steps), jobs)

	r.pool(ctx, steps, jobs)

	names := map[string]bool{}
	if berr != nil {
		names[buildName] = true
		say(r.out, "\n==== RED %s: %v\n%s\n", buildName, berr, broken)
	}
	var sum time.Duration
	for _, s := range steps {
		sum += s.took
		if !s.red {
			for _, line := range strings.Split(s.log, "\n") {
				if markedRe.MatchString(line) {
					r.marked = append(r.marked, s.id()+": "+strings.TrimSpace(line))
				}
			}
			continue
		}
		names[s.guard] = true
		say(r.out, "\n==== RED %s (%.1f s)\n%s==== end of %s\n", s.id(), s.took.Seconds(), s.log, s.id())
	}
	if len(r.marked) > 0 {
		say(r.out, "\nLines of green guards:\n%s\n", strings.Join(r.marked, "\n"))
	}
	slowest := slices.Clone(steps)
	sort.SliceStable(slowest, func(i, j int) bool { return slowest[i].took > slowest[j].took })
	say(r.out, "\nThe slowest steps:\n")
	for _, s := range slowest[:min(10, len(slowest))] {
		say(r.out, "%7.1f s  %s\n", s.took.Seconds(), s.id())
	}
	say(r.out, "%d steps in %.0f s (%.0f s one after another)\n", len(steps), time.Since(t0).Seconds(), sum.Seconds())
	return sortedKeys(names), ctx.Err()
}

// pool runs the steps, jobs at a time. A step starts once those it waits for have
// ended; among the ready ones a step that others wait for goes first.
func (r *round) pool(ctx context.Context, steps []*step, jobs int) {
	byID, waited := map[string]*step{}, map[string]bool{}
	for _, s := range steps {
		byID[s.id()] = s
	}
	for _, s := range steps {
		for _, a := range s.After {
			waited[a] = true
		}
	}
	queue := slices.Clone(steps)
	sort.SliceStable(queue, func(i, j int) bool { return waited[queue[i].id()] && !waited[queue[j].id()] })
	ready := func(s *step) bool {
		for _, a := range s.After {
			if b := byID[a]; b != nil {
				select {
				case <-b.ended:
				default:
					return false
				}
			}
		}
		return true
	}
	var mu sync.Mutex
	change := sync.NewCond(&mu)
	left := len(queue)
	next := func() *step {
		mu.Lock()
		defer mu.Unlock()
		for left > 0 {
			for _, s := range queue {
				if !s.started && ready(s) {
					s.started = true
					left--
					return s
				}
			}
			change.Wait()
		}
		return nil
	}
	var wg sync.WaitGroup
	for range min(jobs, len(steps)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := next(); s != nil; s = next() {
				r.exec(ctx, s)
				mu.Lock()
				close(s.ended)
				word := "ok "
				if s.red {
					word = "RED"
				}
				say(r.out, "%s %6.1f s  %s\n", word, s.took.Seconds(), s.id())
				change.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// exec runs one step in its tree with its own log.
func (r *round) exec(ctx context.Context, s *step) {
	t0 := time.Now()
	fail := func(why string) { s.red, s.log = true, s.log+"run-all: "+why+"\n" }
	defer func() { s.took = time.Since(t0) }()
	script := filepath.Join(r.work, fmt.Sprintf("step-%d.sh", s.order))
	if err := os.WriteFile(script, []byte(s.script), 0o600); err != nil {
		fail(err.Error())
		return
	}
	root := r.root
	if s.Tree != "" {
		root = r.trees[s.Tree]
	}
	ctx, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	c := exec.CommandContext(ctx, "bash", "-e", script) // #nosec G204 -- the script of a manifest of the tree
	c.Dir = filepath.Join(root, s.dir)
	c.Env = append(os.Environ(), "GITHUB_WORKSPACE="+root, "PWD="+c.Dir, "RUNNER_TEMP="+r.temp, "PATH="+r.bin+":"+os.Getenv("PATH"))
	base := func(name string) string {
		switch name {
		case "PATH":
			return r.bin + ":" + os.Getenv("PATH")
		case "RUNNER_TEMP":
			return r.temp
		}
		return os.Getenv(name)
	}
	for _, k := range sortedKeys(s.Env) {
		c.Env = append(c.Env, k+"="+os.Expand(s.Env[k], base))
	}
	// A step ends with everything it started: its own process group.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 10 * time.Second
	var log, stdout bytes.Buffer
	c.Stdout, c.Stderr = &log, &log
	if s.tests {
		c.Stdout = &stdout
	}
	err := c.Run()
	s.log = log.String() + testLog(stdout.String())
	if s.log != "" && !strings.HasSuffix(s.log, "\n") {
		s.log += "\n"
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		fail(fmt.Sprintf("the step did not end within %s", s.limit))
	case err != nil:
		fail(err.Error())
	}
}

// testEvent is a line of `go test -json` (go doc test2json).
type testEvent struct{ Action, Package, Test, Output string }

// testLog makes the log of a tests step from the events of `go test -json`: the last line of
// a package that passed, and all a red one printed, below the names of the tests that were
// running when it ended. The names come from the events, not from the panic of Go's limit,
// whose text differs between versions of Go. What is no event stays as it is.
func testLog(events string) string {
	type result struct {
		lines   []string
		running map[string]bool
		passed  bool
	}
	var log strings.Builder
	packages := map[string]*result{}
	for _, line := range strings.SplitAfter(events, "\n") {
		var e testEvent
		if json.Unmarshal([]byte(line), &e) != nil || e.Action == "" {
			log.WriteString(line)
			continue
		}
		if e.Package == "" { // the compiler, from Go 1.24 on
			log.WriteString(e.Output)
			continue
		}
		p := packages[e.Package]
		if p == nil {
			p = &result{running: map[string]bool{}}
			packages[e.Package] = p
		}
		switch e.Action {
		case "run", "cont":
			p.running[e.Test] = true
		case "pause", "pass", "fail", "skip":
			delete(p.running, e.Test)
			if e.Test == "" {
				p.passed = e.Action != "fail"
			}
		case "output":
			if !frameRe.MatchString(e.Output) {
				p.lines = append(p.lines, e.Output)
			}
		}
	}
	for _, name := range sortedKeys(packages) {
		p := packages[name]
		if p.passed {
			p.lines = p.lines[max(0, len(p.lines)-1):]
		}
		running := sortedKeys(p.running)
		for _, test := range running {
			// A test that waits for its subtest is part of the name of that one.
			if !slices.ContainsFunc(running, func(other string) bool { return strings.HasPrefix(other, test+"/") }) {
				say(&log, "run-all: %s was still running when the tests of %s ended\n", test, name)
			}
		}
		log.WriteString(strings.Join(p.lines, ""))
	}
	return log.String()
}

// removeAll also removes what a step left without the right to write (a module cache).
func removeAll(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) // #nosec G302 -- a folder of this run, about to be removed
		}
		return nil
	})
	return os.RemoveAll(dir)
}
