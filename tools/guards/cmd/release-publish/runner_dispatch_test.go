package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every dispatch step of a chained workflow is recorded for the runner. The runners' push mode
// (scripts/ci-runner/run-push.sh) runs what push-run.txt lists and starts next only what a
// workflow recorded with the shim image/gh-dispatch.sh; a `gh workflow run` that is not recorded
// stops the chain (axon-build.yaml, bound to the machine by host-jobs.txt, ran into
// "gh: command not found"). For each chained workflow with a dispatch step, this runs
// run-workflow.sh's wiring in the workflow's mode (the job image, or the machine for a
// host-jobs.txt bind line), hands its act flags to the step as act v0.2.98 does, and runs the
// step's command with the shim: a record must be written, and a gh of the machine's own is never
// reached. (Here and not in the runner tool's tests: the runner's release build sees only
// scripts/ci-runner, never .github/workflows. The runner tool's own known-answer tests are
// scripts/ci-runner/ownci/dispatch_test.go; this emulation is the same, kept apart because the
// two are separate modules.)

func runnerFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "ci-runner", name)) // #nosec G304 -- a file of the runner tool of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runnerDispatchWiring returns the lines of run-workflow.sh that wire the recording: the
// `if [ "$EVENT" != pull_request ]; then` around the comment naming image/gh-dispatch.sh, up to
// its own `fi`.
func runnerDispatchWiring(t *testing.T) string {
	t.Helper()
	lines := strings.Split(runnerFile(t, "run-workflow.sh"), "\n")
	at := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "# gh workflow run is recorded here for the runner (image/gh-dispatch.sh)." {
			if at >= 0 {
				t.Fatal("run-workflow.sh names the dispatch recording twice")
			}
			at = i
		}
	}
	if at < 1 || strings.TrimSpace(lines[at-1]) != `if [ "$EVENT" != pull_request ]; then` {
		t.Fatal("run-workflow.sh has no dispatch recording under `if [ \"$EVENT\" != pull_request ]; then`")
	}
	open := lines[at-1]
	indent := open[:len(open)-len(strings.TrimLeft(open, " \t"))]
	for j := at; j < len(lines); j++ {
		if lines[j] == indent+"fi" {
			return strings.Join(lines[at-1:j+1], "\n")
		}
	}
	t.Fatal("the dispatch recording of run-workflow.sh has no closing fi")
	return ""
}

// dispatchCommands returns the `gh workflow run ...` commands of a workflow's steps, a command
// continued with a backslash joined into one line; an expression ${{ ... }} becomes a word.
func dispatchCommands(lines []string) []string {
	expr := regexp.MustCompile(`\$\{\{[^}]*\}\}`)
	var cmds []string
	for i := 0; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		s = strings.TrimPrefix(strings.TrimPrefix(s, "- "), "run: ")
		if !strings.HasPrefix(s, "gh workflow run ") {
			continue
		}
		for strings.HasSuffix(s, `\`) && i+1 < len(lines) {
			i++
			s = strings.TrimSuffix(s, `\`) + " " + strings.TrimSpace(lines[i])
		}
		cmds = append(cmds, expr.ReplaceAllString(s, "expr"))
	}
	return cmds
}

// recordedDispatch runs the wiring with the runner's variables and the step's command in the
// environment act gives it, and returns the records left in the run's dispatch folder. act v0.2.98
// merges its --env last (pkg/runner/run_context.go:87) and adds the machine's own environment
// only for names not set yet (run_context.go:235-242); its --container-options reach a container
// only. The machine has a gh of its own, which must never be reached.
func recordedDispatch(t *testing.T, wiring, command string, onhost bool) [][]string {
	t.Helper()
	here, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "scripts", "ci-runner"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	run := filepath.Join(tmp, "run")
	machine := filepath.Join(tmp, "machine")
	image := filepath.Join(tmp, "image", "usr", "local", "bin") // image/Containerfile: COPY gh-dispatch.sh /usr/local/bin/gh
	for _, d := range []string{filepath.Join(run, "dispatch"), machine, image} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"date", "mkdir", "ln"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not on this host: %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(machine, tool)); err != nil {
			t.Fatal(err)
		}
	}
	err = os.WriteFile(filepath.Join(machine, "gh"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$0.reached\"\n"), 0o700) // #nosec G306 -- a test's stand-in program
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(here, "image", "gh-dispatch.sh"), filepath.Join(image, "gh")); err != nil {
		t.Fatal(err)
	}
	onhostWord := "false"
	env := map[string]string{"PATH": image + ":" + machine, "GITHUB_REPOSITORY": "openova-io/openova"}
	if onhost {
		onhostWord = "true"
		env["PATH"] = machine
	}
	script := "set --\ncopts=\"--label guard\"\n" + wiring +
		"\nfor a in \"$@\"; do printf 'ARG %s\\n' \"$a\"; done\nprintf 'COPTS %s\\n' \"$copts\"\n"
	w := exec.Command("/bin/sh", "-c", script) // #nosec G204 -- the wiring of run-workflow.sh of this repository
	w.Env = []string{"PATH=" + machine, "here=" + here, "run=" + run, "onhost=" + onhostWord, "EVENT=push"}
	out, err := w.CombinedOutput()
	if err != nil {
		t.Fatalf("the dispatch wiring of run-workflow.sh failed: %v\n%s", err, out)
	}
	var args, copts []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		switch {
		case strings.HasPrefix(l, "ARG "):
			args = append(args, strings.TrimPrefix(l, "ARG "))
		case strings.HasPrefix(l, "COPTS "):
			copts = strings.Fields(strings.TrimPrefix(l, "COPTS "))
		default:
			t.Fatalf("the dispatch wiring of run-workflow.sh printed %q", l)
		}
	}
	mounts := map[string]string{}
	for i := 2; i < len(copts); i += 2 {
		if copts[i] != "-v" || i+1 >= len(copts) || !strings.Contains(copts[i+1], ":") {
			t.Fatalf("the dispatch wiring hands act a container option this guard does not know: %v", copts)
		}
		src, dst, _ := strings.Cut(copts[i+1], ":")
		mounts[dst] = src
	}
	for i := 0; i < len(args); i += 2 {
		if args[i] != "--env" || i+1 >= len(args) || !strings.Contains(args[i+1], "=") {
			t.Fatalf("the dispatch wiring hands act a flag this guard does not know: %v", args)
		}
		k, v, _ := strings.Cut(args[i+1], "=")
		if !onhost {
			for dst, src := range mounts {
				if v == dst || strings.HasPrefix(v, dst+"/") {
					v = src + strings.TrimPrefix(v, dst)
				}
			}
		}
		env[k] = v
	}
	step := exec.Command("/bin/sh", "-c", command) // #nosec G204 -- a dispatch step of a workflow of this repository
	for k, v := range env {
		step.Env = append(step.Env, k+"="+v)
	}
	if out, err := step.CombinedOutput(); err != nil {
		t.Logf("the step ended with %v: %s", err, out)
	}
	reached := filepath.Join(machine, "gh.reached")
	b, err := os.ReadFile(reached) // #nosec G304 -- the guard's own file
	if err == nil {
		t.Errorf("the step reached the machine's own gh: %s", b)
	}
	paths, _ := filepath.Glob(filepath.Join(run, "dispatch", "*.args"))
	var recs [][]string
	for _, p := range paths {
		b, err := os.ReadFile(p) // #nosec G304 -- the guard's own run folder
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"))
	}
	return recs
}

func TestEveryChainedDispatchIsRecordedByTheRunner(t *testing.T) {
	wiring := runnerDispatchWiring(t)
	bound := map[string]bool{}
	for _, l := range strings.Split(runnerFile(t, "host-jobs.txt"), "\n") {
		if f := strings.Fields(l); len(f) >= 3 && f[2] == "bind" {
			bound[f[0]] = true
		}
	}
	withDispatch, recorded := 0, 0
	for _, l := range strings.Split(runnerFile(t, "push-run.txt"), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		wf := f[0]
		cmds := dispatchCommands(workflowFile(t, wf))
		if len(cmds) == 0 {
			continue
		}
		withDispatch++
		mode := "in the job image"
		if bound[wf] {
			mode = "on the machine (host-jobs.txt bind)"
		}
		ok := true
		for _, c := range cmds {
			target := strings.Fields(c)[3]
			recs := recordedDispatch(t, wiring, c, bound[wf])
			if len(recs) != 1 || len(recs[0]) < 3 || recs[0][0] != "workflow" || recs[0][1] != "run" || recs[0][2] != target {
				t.Errorf("%s runs %s: its dispatch %q is not recorded for the runner (records %q), so the chain stops there", wf, mode, c, recs)
				ok = false
			}
		}
		if ok {
			recorded++
		}
	}
	if withDispatch == 0 {
		t.Fatal("no chained workflow of push-run.txt has a dispatch step: the reading of the workflows is wrong")
	}
	t.Logf("%d of %d chained workflows with a dispatch step are recorded by the runner", recorded, withDispatch)
}
