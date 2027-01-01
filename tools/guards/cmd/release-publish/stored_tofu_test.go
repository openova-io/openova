package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The workflows of a release take OpenTofu from the check machine's store
// (scripts/ci-runner/stored-tofu.sh): the action that installs it asks the publisher's site for its
// list of versions, also for a pinned version, and a slow answer ended a release run.

const storedTofuRun = "sh scripts/ci-runner/stored-tofu.sh"

// jobRE is the first line of a job of a workflow.
var jobRE = regexp.MustCompile(`^  [A-Za-z0-9_-]+:$`)

// storedTofu runs the step's script beside a versions.env that pins the program pinned, with the
// file stored in the machine's store (none when it is empty) and every outside address refused:
// curl, wget and git fail and leave a mark, and the proxies name a closed port. It returns the
// output, the folder the step puts on the PATH, and the error of the step.
func storedTofu(t *testing.T, pinned, stored string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	script := write("runner/stored-tofu.sh", runnerFile(t, "stored-tofu.sh"), 0o600)
	pin := regexp.MustCompile(`(?m)^TOFU_BIN_SHA256=[0-9a-f]{64}$`)
	versions := runnerFile(t, "versions.env")
	if len(pin.FindAllString(versions, -1)) != 1 {
		t.Fatal("versions.env does not pin the checksum of the OpenTofu program (TOFU_BIN_SHA256) once")
	}
	write("runner/versions.env", pin.ReplaceAllString(versions, fmt.Sprintf("TOFU_BIN_SHA256=%x", sha256.Sum256([]byte(pinned)))), 0o600)
	asked := filepath.Join(dir, "asked")
	for _, tool := range []string{"curl", "wget", "git"} {
		write("refuse/"+tool, "#!/bin/sh\necho \"$0 $*\" >> '"+asked+"'\nexit 7\n", 0o700)
	}
	program := filepath.Join(dir, "store", "tofu")
	if stored != "" {
		write("store/tofu", stored, 0o700)
	}
	path := write("path", "", 0o600)
	cmd := exec.Command("sh", script, program) //nolint:gosec // G204: the script of this tree, in the test's own folder
	const closed = "http://127.0.0.1:9"
	cmd.Env = []string{
		"PATH=" + filepath.Join(dir, "refuse") + ":" + os.Getenv("PATH"),
		"RUNNER_TEMP=" + filepath.Join(dir, "temp"), "GITHUB_PATH=" + path,
		"http_proxy=" + closed, "https_proxy=" + closed, "ALL_PROXY=" + closed,
	}
	out, err := cmd.CombinedOutput()
	if b, e := os.ReadFile(asked); e == nil { //nolint:gosec // G304: a file of the test's own folder
		t.Errorf("the step asks an outside site: %s", b)
	}
	added, e := os.ReadFile(path) //nolint:gosec // G304: a file of the test's own folder
	if e != nil {
		t.Fatal(e)
	}
	return string(out), strings.TrimSpace(string(added)), err
}

func TestTheStoredOpenTofuNeedsNoOutsideSite(t *testing.T) {
	const program = "#!/bin/sh\necho stored\n"
	out, dir, err := storedTofu(t, program, program)
	if err != nil {
		t.Fatalf("the step fails with the outside refused: %v\n%s", err, out)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("the step puts %q on the PATH, want a folder that holds tofu alone: %v %v", dir, entries, err)
	}
	b, err := exec.Command(filepath.Join(dir, "tofu")).Output() //nolint:gosec // G204: the test's own stand-in program
	if err != nil || string(b) != "stored\n" {
		t.Errorf("the tofu on the PATH is not the stored program: %q %v", b, err)
	}
}

func TestAnotherOrNoStoredOpenTofuIsRed(t *testing.T) {
	for name, c := range map[string]struct{ stored, says string }{
		"another program": {"#!/bin/sh\necho another\n", "has the checksum"},
		"no program":      {"", "is not on this machine"},
	} {
		out, dir, err := storedTofu(t, "#!/bin/sh\necho stored\n", c.stored)
		if err == nil || dir != "" || !strings.Contains(out, "::error") || !strings.Contains(out, c.says) {
			t.Errorf("%s: the step ends with %v, PATH %q, and says %q; want red, nothing on the PATH and %q", name, err, dir, out, c.says)
		}
	}
}

// releaseWorkflows returns the workflows that make, sign, stage, install and judge a release, and
// every workflow they call.
func releaseWorkflows(t *testing.T) []string {
	next := []string{"release-train.yaml", "release-fill.yaml", "release-flight.yaml", "release-gate.yaml", "release-night-end.yaml", "cut-release-candidate.yaml", "release-key-resign.yaml", "blueprint-release.yaml"}
	seen := map[string]bool{}
	var names []string
	for len(next) > 0 {
		name := next[0]
		next = next[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
		for _, m := range calledRE.FindAllStringSubmatch(strings.Join(workflowFile(t, name), "\n"), -1) {
			next = append(next, m[1])
		}
	}
	return names
}

// TestAReleaseTakesOpenTofuFromTheStore holds that no step a release runs uses the installing
// action, and that the three jobs that need OpenTofu take the stored one before the step that
// uses it. A step under github.event_name == 'pull_request' is no step of a release.
func TestAReleaseTakesOpenTofuFromTheStore(t *testing.T) {
	const onlyPR = "github.event_name == 'pull_request'"
	names := releaseWorkflows(t)
	if !strings.Contains(strings.Join(names, " "), "foundation-gate.yaml") {
		t.Fatalf("release-gate.yaml no longer calls foundation-gate.yaml: %v", names)
	}
	for _, name := range names {
		lines := workflowFile(t, name)
		for i, l := range lines {
			if !strings.Contains(l, "opentofu/setup-opentofu@") {
				continue
			}
			if i == 0 || strings.TrimSpace(lines[i-1]) != "if: "+onlyPR {
				t.Errorf("%s line %d installs OpenTofu in a release from its publisher's site; use %q", name, i+1, storedTofuRun)
			}
		}
	}
	for _, c := range []struct{ file, job, cond, user string }{
		{"release-train.yaml", "cut", "github.event_name == 'workflow_dispatch'", "cloudinit-size-check.sh both"},
		{"release-flight.yaml", "rules", "github.event_name == 'workflow_dispatch'", "cloudinit-size-check.sh both"},
		{"foundation-gate.yaml", "unit", "github.event_name != 'pull_request'", "go test -count=1 -timeout 30m ./..."},
	} {
		store, user, in := -1, -1, false
		lines := workflowFile(t, c.file)
		for i, l := range lines {
			if jobRE.MatchString(l) {
				in = l == "  "+c.job+":"
			}
			if !in || strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			if strings.TrimSpace(l) == "run: "+storedTofuRun {
				store = i + 1
				same(t, c.file+": the line before the stored OpenTofu", strings.TrimSpace(lines[i-1]), "if: "+c.cond)
			}
			if user < 0 && strings.Contains(l, c.user) {
				user = i + 1
			}
		}
		if store < 0 || user < store {
			t.Errorf("%s job %s: the stored OpenTofu is line %d and its user line %d, want it before", c.file, c.job, store, user)
		}
	}
}

// TestTheRunnerShowsTheStoreToALightReleaseJob runs the lines of run-workflow.sh that mount the
// program: a light job of a push or a dispatch sees it read only; a pull request's job, a job on
// the machine and a machine without the file get no mount.
func TestTheRunnerShowsTheStoreToALightReleaseJob(t *testing.T) {
	text := runnerFile(t, "run-workflow.sh")
	block := regexp.MustCompile(`(?m)^  if .*\[ -f /usr/local/bin/tofu \]; then\n.*\n  fi$`).FindAllString(text, -1)
	if len(block) != 1 {
		t.Fatalf("run-workflow.sh mounts the stored OpenTofu %d times, want once", len(block))
	}
	present := filepath.Join(t.TempDir(), "tofu")
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const mount = "-v /usr/local/bin/tofu:/usr/local/bin/tofu:ro"
	for _, c := range []struct{ event, onhost, file, want string }{
		{"workflow_dispatch", "false", present, mount},
		{"push", "", present, mount},
		{"pull_request", "false", present, ""},
		{"workflow_dispatch", "true", present, ""},
		{"workflow_dispatch", "false", present + "-missing", ""},
	} {
		script := "set -eu\ncopts=\n" + strings.Replace(block[0], "-f /usr/local/bin/tofu ", "-f \"$FILE\" ", 1) + "\necho $copts\n"
		cmd := exec.Command("sh", "-c", script) //nolint:gosec // G204: the lines of run-workflow.sh of this tree
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "EVENT=" + c.event, "onhost=" + c.onhost, "FILE=" + c.file}
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != c.want {
			t.Errorf("event %s, on the machine %q, file %s: the job gets %q (%v), want %q", c.event, c.onhost, filepath.Base(c.file), out, err, c.want)
		}
	}
}
