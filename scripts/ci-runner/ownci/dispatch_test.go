package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A job's `gh workflow run ...` is recorded for the runner (image/gh-dispatch.sh) whether the job
// runs in the job image or on the machine (host-jobs.txt bind): run-push.sh starts what is
// recorded in the run's dispatch folder next, and nothing else. These tests run the wiring of
// run-workflow.sh itself, hand its act flags to the step as act v0.2.98 does, and run the step's
// command with the shim of this tree.

// The dispatch of axon-build.yaml, the chain's first stop on the machine.
const axonDispatch = `gh workflow run blueprint-release.yaml --repo "${GITHUB_REPOSITORY}" --ref main -f blueprint=axon -f tree=products`

var axonRecord = []string{"workflow", "run", "blueprint-release.yaml", "--repo", "openova-io/openova", "--ref", "main", "-f", "blueprint=axon", "-f", "tree=products"}

// dispatchWiring returns the lines of run-workflow.sh that wire the recording: the
// `if [ "$EVENT" != pull_request ]; then` around the comment naming image/gh-dispatch.sh, up to
// its own `fi`.
func dispatchWiring(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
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

// machineDir makes the tools of a machine (and of the image's system folders) as links to this
// host's, and nothing else: no folder of this host is on a test's PATH, so a gh of this host is
// never reached.
func machineDir(t *testing.T, tools ...string) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "machine")
	if err := os.MkdirAll(d, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not on this host: %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(d, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// withOwnGh puts a gh of the machine's own in the machine folder; it leaves gh.reached beside it
// when a step reaches it.
func withOwnGh(t *testing.T, machine string) string {
	t.Helper()
	gh := filepath.Join(machine, "gh")
	err := os.WriteFile(gh, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$0.reached\"\n"), 0o700) // #nosec G306 -- a test's stand-in program
	if err != nil {
		t.Fatal(err)
	}
	return gh + ".reached"
}

// stepEnv runs the wiring with the runner's variables (here, run, onhost, EVENT=push) and returns
// the environment act gives the job's steps: the machine's (host) or the image's, with act's
// --env values over it. act v0.2.98 merges its --env last (pkg/runner/run_context.go:87) and adds
// the machine's own environment only for names not set yet (run_context.go:235-242); its
// --container-options reach a container only. In the image a value under a mount's target is
// the mounted folder of the machine.
func stepEnv(t *testing.T, here, run, machine string, onhost bool, base map[string]string) map[string]string {
	t.Helper()
	script := "set --\ncopts=\"--label ownci-test\"\n" + dispatchWiring(t) +
		"\nfor a in \"$@\"; do printf 'ARG %s\\n' \"$a\"; done\nprintf 'COPTS %s\\n' \"$copts\"\n"
	cmd := exec.Command("/bin/sh", "-c", script) // #nosec G204 -- the wiring of run-workflow.sh of this tree
	cmd.Env = []string{"PATH=" + machine, "here=" + here, "run=" + run, "onhost=" + strconv.FormatBool(onhost), "EVENT=push"}
	out, err := cmd.CombinedOutput()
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
			t.Fatalf("the dispatch wiring hands act a container option this test does not know: %v", copts)
		}
		src, dst, _ := strings.Cut(copts[i+1], ":")
		mounts[dst] = src
	}
	env := map[string]string{}
	for k, v := range base {
		env[k] = v
	}
	for i := 0; i < len(args); i += 2 {
		if args[i] != "--env" || i+1 >= len(args) || !strings.Contains(args[i+1], "=") {
			t.Fatalf("the dispatch wiring hands act a flag this test does not know: %v", args)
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
	return env
}

// imageBin is the job image's folder that holds gh: the shim, put where image/Containerfile
// copies it (the build context is the folder above image/).
func imageBin(t *testing.T, here string) string {
	t.Helper()
	b, err := os.ReadFile("../image/Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	dest := ""
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "COPY" && f[1] == "image/gh-dispatch.sh" {
			dest = f[2]
		}
	}
	if !strings.HasSuffix(dest, "/gh") {
		t.Fatalf("image/Containerfile does not copy gh-dispatch.sh as gh (got %q)", dest)
	}
	bin := filepath.Join(t.TempDir(), "image", filepath.Dir(dest))
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(here, "image", "gh-dispatch.sh"), filepath.Join(bin, "gh")); err != nil {
		t.Fatal(err)
	}
	return bin
}

// runDispatch runs the step's command as a job in the image or on the machine does and returns
// the one record it left in the run's dispatch folder.
func runDispatch(t *testing.T, onhost, ownGh bool, command string) (run string, record []string) {
	t.Helper()
	here, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	run = filepath.Join(t.TempDir(), "run")
	// run-workflow.sh makes the folder of a push or dispatch run (mkdir -p "$run/dispatch").
	if err := os.MkdirAll(filepath.Join(run, "dispatch"), 0o750); err != nil {
		t.Fatal(err)
	}
	machine := machineDir(t, "date", "mkdir", "ln")
	reached := ""
	if ownGh {
		reached = withOwnGh(t, machine)
	}
	base := map[string]string{"PATH": machine, "GITHUB_REPOSITORY": "openova-io/openova"}
	if !onhost {
		base["PATH"] = imageBin(t, here) + ":" + machine
	}
	env := stepEnv(t, here, run, machine, onhost, base)
	cmd := exec.Command("/bin/sh", "-c", command) // #nosec G204 -- a workflow's dispatch step
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("the dispatch step failed (onhost=%v): %v\n%s", onhost, err, out)
	}
	if reached != "" {
		if b, err := os.ReadFile(reached); err == nil { // #nosec G304 -- the test's own file
			t.Errorf("the dispatch step reached the machine's own gh (onhost=%v): %s", onhost, b)
		}
	}
	got, _ := filepath.Glob(filepath.Join(run, "dispatch", "*.args"))
	if len(got) != 1 {
		t.Fatalf("the dispatch step left %d records in the run's dispatch folder (onhost=%v), want 1\n%s", len(got), onhost, out)
	}
	b, err := os.ReadFile(got[0]) // #nosec G304 -- the test's own run folder
	if err != nil {
		t.Fatal(err)
	}
	return run, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func wantRecord(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the record is %q, want %q", got, want)
	}
}

func TestADispatchOfAJobInTheImageIsRecorded(t *testing.T) {
	_, rec := runDispatch(t, false, false, axonDispatch)
	wantRecord(t, rec, axonRecord)
}

func TestADispatchOfAJobOnTheMachineIsRecorded(t *testing.T) {
	t.Run("a machine without gh", func(t *testing.T) {
		_, rec := runDispatch(t, true, false, axonDispatch)
		wantRecord(t, rec, axonRecord)
	})
	t.Run("a machine with a gh of its own", func(t *testing.T) {
		_, rec := runDispatch(t, true, true, axonDispatch)
		wantRecord(t, rec, axonRecord)
	})
}

// The record reads back as run-push.sh reads it (the lines that queue the dispatch it recorded):
// the workflow and every input, exactly.
func TestADispatchKeepsItsInputs(t *testing.T) {
	b, err := os.ReadFile("../run-push.sh")
	if err != nil {
		t.Fatal(err)
	}
	var reader []string
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		s := strings.TrimSpace(l)
		if strings.HasPrefix(s, `a="$(awk 'NR > 2' "$run/dispatch/$f" | awk '`) {
			if reader != nil {
				t.Fatal("run-push.sh reads a dispatch record twice")
			}
			in = true
		}
		if in {
			reader = append(reader, l)
			in = !strings.HasSuffix(s, `')"`)
		}
	}
	if len(reader) == 0 || in {
		t.Fatal("run-push.sh has no reading of a dispatch record")
	}
	machine := machineDir(t, "awk")
	for _, onhost := range []bool{false, true} {
		run, _ := runDispatch(t, onhost, true, axonDispatch)
		got, _ := filepath.Glob(filepath.Join(run, "dispatch", "*.args"))
		cmd := exec.Command("/bin/sh", "-c", strings.Join(reader, "\n")+"\nprintf '%s' \"$a\"") // #nosec G204 -- the reading of run-push.sh of this tree
		cmd.Env = []string{"PATH=" + machine, "run=" + run, "f=" + filepath.Base(got[0])}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run-push.sh's reading of the record failed: %v\n%s", err, out)
		}
		if want := "blueprint-release.yaml blueprint=axon tree=products"; string(out) != want {
			t.Errorf("run-push.sh queues %q (onhost=%v), want %q", out, onhost, want)
		}
	}
}
