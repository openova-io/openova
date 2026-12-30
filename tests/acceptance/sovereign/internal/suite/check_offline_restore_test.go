package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// offlineRestoreKeys is a folder of the drill's files: the key backup
// tofu-state.backup, the bucket's credentials bucket, the OpenTofu CLI
// configuration mirror.tfrc and the program bin/tofu.
func offlineRestoreKeys(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"bucket", "bin"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"tofu-state.backup", "mirror.tfrc", "bin/tofu"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// offlineRestoreEnv is a run that gives the drill every required input, the
// paths in a folder of offlineRestoreKeys, with some variables replaced:
// name, value, ...
func offlineRestoreEnv(t *testing.T, override ...string) func(string) string {
	t.Helper()
	keys := offlineRestoreKeys(t)
	env := map[string]string{
		"RESTORE_DRILL_KEY_BACKUP":         filepath.Join(keys, "tofu-state.backup"),
		"RESTORE_DRILL_BUCKET":             "sovereign-state",
		"RESTORE_DRILL_ENDPOINT":           "http://127.0.0.1:8333",
		"RESTORE_DRILL_BUCKET_CREDENTIALS": filepath.Join(keys, "bucket"),
	}
	for i := 0; i+1 < len(override); i += 2 {
		env[override[i]] = override[i+1]
	}
	return func(k string) string { return env[k] }
}

// drillResult is the result line sovereign-ops writes.
func drillResult(result, errText string, evidence ...string) string {
	return canaryJSON(obj{"command": "restore-drill", "result": result, "evidence": evidence, "error": errText})
}

// offlineRestoreFake stands for the go build and the run of sovereign-ops.
type offlineRestoreFake struct {
	buildErr error
	code     int
	out      string
	err      error
	builds   [][]string
	calls    [][]string
}

func (f *offlineRestoreFake) build(_ context.Context, root, bin string) error {
	f.builds = append(f.builds, []string{root, bin})
	return f.buildErr
}

func (f *offlineRestoreFake) drill(_ context.Context, bin string, args ...string) (int, string, error) {
	f.calls = append(f.calls, append([]string{bin}, args...))
	return f.code, f.out, f.err
}

func offlineRestoreStatus(override ...string) string {
	return ownStatus(append([]string{"pivot.stateResources", "2", "pivot.stateLineage", "8c0e5d1a"}, override...)...)
}

func TestOfflineRestore(t *testing.T) {
	good := canaryFake{ownGetStatus: offlineRestoreStatus()}
	pass := drillResult("success", "", "the state at s3://sovereign-state/tofu-state/sovereign-base/terraform.tfstate opened with the key backup", "the number of resources matches the recorded 2")
	mismatch := "the state at s3://sovereign-state/tofu-state/sovereign-base/terraform.tfstate holds 1 resources, the cutover recorded 2"
	cases := []struct {
		name  string
		fake  canaryFake
		env   []string
		root  string
		drill offlineRestoreFake
		steps int
		want  map[string]string
	}{
		{name: "the offline backup opens the state and finds the recorded number of resources", fake: good, root: "/repo",
			drill: offlineRestoreFake{out: "progress\n" + pass + "\n"}, steps: 4},
		{name: "the ownership pivot has not pushed the state", fake: good.with(ownGetStatus, offlineRestoreStatus("pivot.state-push", "running")),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": `pivot.state-push="running"`}},
		{name: "the cutover recorded no number of resources", fake: good.with(ownGetStatus, offlineRestoreStatus("pivot.stateResources", "")),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": `pivot.stateResources="" is not a number of resources`}},
		{name: "the recorded number is not a number", fake: good.with(ownGetStatus, offlineRestoreStatus("pivot.stateResources", "two")),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": `pivot.stateResources="two" is not a number of resources`}},
		{name: "the recorded number is below zero", fake: good.with(ownGetStatus, offlineRestoreStatus("pivot.stateResources", "-1")),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": `pivot.stateResources="-1" is not a number of resources`}},
		{name: "the status of the cutover cannot be read", fake: good.with(ownGetStatus, `ERROR configmaps "self-sovereign-cutover-status" not found`),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": `"self-sovereign-cutover-status" not found`}},
		{name: "the status of the cutover is not JSON", fake: good.with(ownGetStatus, "configmap/self-sovereign-cutover-status"),
			root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 1,
			want: map[string]string{"SOV-G09.1": "did not print JSON"}},
		{name: "the run gives neither the key backup nor the endpoint", fake: good,
			env: []string{"RESTORE_DRILL_KEY_BACKUP", "", "RESTORE_DRILL_ENDPOINT", "  "}, root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 2,
			want: map[string]string{"SOV-G09.2": "the run does not give RESTORE_DRILL_KEY_BACKUP, RESTORE_DRILL_ENDPOINT: the drill has no input"}},
		{name: "the run gives no bucket credentials", fake: good,
			env: []string{"RESTORE_DRILL_BUCKET_CREDENTIALS", ""}, root: "/repo", drill: offlineRestoreFake{out: pass}, steps: 2,
			want: map[string]string{"SOV-G09.2": "the run does not give RESTORE_DRILL_BUCKET_CREDENTIALS:"}},
		{name: "the run names no binary and has no checkout", fake: good, drill: offlineRestoreFake{out: pass}, steps: 3,
			want: map[string]string{"SOV-G09.3": "names no sovereign-ops binary (SOVEREIGN_OPS) and has no checkout"}},
		{name: "sovereign-ops does not build", fake: good, root: "/repo",
			drill: offlineRestoreFake{buildErr: errors.New("go build in core/cmd/sovereign-ops: exit status 1: undefined: restore.Main"), out: pass}, steps: 3,
			want: map[string]string{"SOV-G09.3": "undefined: restore.Main"}},
		{name: "sovereign-ops does not run", fake: good, root: "/repo",
			drill: offlineRestoreFake{err: errors.New("sovereign-ops did not run: permission denied")}, steps: 4,
			want: map[string]string{"SOV-G09.4": "sovereign-ops did not run: permission denied"}},
		{name: "the state holds another number of resources", fake: good, root: "/repo",
			drill: offlineRestoreFake{code: 1, out: drillResult("failed", mismatch)}, steps: 4,
			want: map[string]string{"SOV-G09.4": `restore-drill exited 1 with result "failed": ` + mismatch}},
		{name: "the drill ends without its result line", fake: good, root: "/repo",
			drill: offlineRestoreFake{code: 2, out: pass + "\npanic: runtime error\n"}, steps: 4,
			want: map[string]string{"SOV-G09.4": "restore-drill exited 2 and its last line is not its result: panic: runtime error"}},
		{name: "the drill exits 0 with a failed result", fake: good, root: "/repo",
			drill: offlineRestoreFake{out: drillResult("failed", mismatch)}, steps: 4,
			want: map[string]string{"SOV-G09.4": `restore-drill exited 0 with result "failed"`}},
		{name: "the drill reports success and exits 3", fake: good, root: "/repo",
			drill: offlineRestoreFake{code: 3, out: pass}, steps: 4,
			want: map[string]string{"SOV-G09.4": `restore-drill exited 3 with result "success"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.drill
			c := offlineRestoreCheck{kubectl: tc.fake.kubectl, env: offlineRestoreEnv(t, tc.env...), build: f.build, drill: f.drill}
			r := runCheck(t, "offline-restore", c, &CheckContext{RepoRoot: tc.root})
			got := map[string]*Step{}
			for _, s := range r.run.Steps {
				got[s.ID] = s
			}
			if len(got) != tc.steps {
				t.Fatalf("%d steps, want %d: %v", len(got), tc.steps, failedSteps(r))
			}
			for id, s := range got {
				want, bad := tc.want[id]
				if !bad {
					if s.Status != Pass {
						t.Errorf("%s failed: %s", id, s.Error)
					}
					continue
				}
				if s.Status != Fail || !strings.Contains(s.Error, want) {
					t.Errorf("%s = %s %q, want a failure containing %q", id, s.Status, s.Error, want)
				}
			}
			if (r.run.Checks[0].Status == Pass) != (tc.want == nil) {
				t.Errorf("the check is %s", r.run.Checks[0].Status)
			}
			if tc.steps < 4 && len(f.calls) != 0 {
				t.Errorf("the drill ran after step %d failed: %v", tc.steps, f.calls)
			}
		})
	}
	t.Run("a path that is not there is refused by its variable's name", offlineRestoreRefusesAPathThatIsNotThere)
}

// offlineRestoreCaller makes a folder of offlineRestoreKeys the working
// folder of the test and returns it as os.Getwd names it; the test's end
// returns to the folder it started in. The module is on Go 1.23, which has
// no testing.T.Chdir, and none of the callers runs in parallel.
func offlineRestoreCaller(t *testing.T) string {
	t.Helper()
	back, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(offlineRestoreKeys(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(back); err != nil {
			t.Error(err)
		}
	})
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

// The drill gets the run's inputs and the number of resources the cutover
// recorded; a named binary is run as it is, without a build. Every path is
// absolute against the check's working folder; a program named without a
// separator stays a lookup on PATH.
func TestOfflineRestoreGivesTheDrillItsInputsAndTheRecordedCount(t *testing.T) {
	caller := offlineRestoreCaller(t)
	f := offlineRestoreFake{out: drillResult("success", "", "the number of resources matches the recorded 7")}
	env := offlineRestoreEnv(t, "SOVEREIGN_OPS", " /opt/sovereign-ops ", "RESTORE_DRILL_KEY_BACKUP", "tofu-state.backup", "RESTORE_DRILL_BUCKET_CREDENTIALS", " ./bucket ",
		"RESTORE_DRILL_TOFU_CLI_CONFIG", "mirror.tfrc", "RESTORE_DRILL_REGION", "eu-central-1", "RESTORE_DRILL_BAO", "bao", "RESTORE_DRILL_TOFU", "bin/tofu")
	fake := canaryFake{ownGetStatus: offlineRestoreStatus("pivot.stateResources", "7")}
	r := runCheck(t, "offline-restore", offlineRestoreCheck{kubectl: fake.kubectl, env: env, build: f.build, drill: f.drill}, &CheckContext{RepoRoot: "/repo"})
	if r.run.Checks[0].Status != Pass {
		t.Fatalf("the check is %s: %v", r.run.Checks[0].Status, failedSteps(r))
	}
	if len(f.builds) != 0 {
		t.Errorf("the check built sovereign-ops although the run names one: %v", f.builds)
	}
	want := []string{"/opt/sovereign-ops", "restore-drill",
		"--key-backup", filepath.Join(caller, "tofu-state.backup"), "--bucket", "sovereign-state", "--endpoint", "http://127.0.0.1:8333",
		"--bucket-credentials", filepath.Join(caller, "bucket"), "--region", "eu-central-1", "--tofu-cli-config", filepath.Join(caller, "mirror.tfrc"),
		"--bao", "bao", "--tofu", filepath.Join(caller, "bin", "tofu"), "--expect-resources", "7"}
	if len(f.calls) != 1 || !reflect.DeepEqual(f.calls[0], want) {
		t.Errorf("the drill ran as %v, want %v", f.calls, want)
	}
	for _, s := range r.run.Steps {
		if s.ID == "SOV-G09.4" && s.Evidence["drill.1"] != "the number of resources matches the recorded 7" {
			t.Errorf("the drill's evidence is not in the step: %v", s.Evidence)
		}
	}
}

// For each path variable of offlineRestoreInputs, a path that is not there
// fails step 2 with the variable's name and the path of the working folder:
// no folder is made and the drill does not run. TestOfflineRestore runs it.
func offlineRestoreRefusesAPathThatIsNotThere(t *testing.T) {
	caller := offlineRestoreCaller(t)
	fake := canaryFake{ownGetStatus: offlineRestoreStatus()}
	tested := 0
	for _, in := range offlineRestoreInputs {
		if in.names == offlineRestoreText {
			continue
		}
		tested++
		missing := "missing"
		if in.names == offlineRestoreProgram {
			missing = "./missing"
		}
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		f := offlineRestoreFake{out: drillResult("success", "")}
		env := offlineRestoreEnv(t, "SOVEREIGN_OPS", "/opt/sovereign-ops", in.env, missing)
		r := runCheck(t, "offline-restore", offlineRestoreCheck{kubectl: fake.kubectl, env: env, build: f.build, drill: f.drill}, &CheckContext{RepoRoot: "/repo"})
		want := in.env + ": stat " + filepath.Join(caller, "missing") + ": "
		var step2 *Step
		for _, s := range r.run.Steps {
			if s.ID == "SOV-G09.2" {
				step2 = s
			}
		}
		if step2 == nil || step2.Status != Fail || !strings.HasPrefix(step2.Error, want) || len(r.run.Steps) != 2 {
			t.Errorf("a missing %s: want step 2 to fail with %q, got %v", in.env, want, failedSteps(r))
		}
		if len(f.calls) != 0 || len(f.builds) != 0 {
			t.Errorf("a missing %s: the drill ran %v, built %v", in.env, f.calls, f.builds)
		}
		if made, err := os.ReadDir(tmp); err != nil || len(made) != 0 {
			t.Errorf("a missing %s made %v (%v)", in.env, made, err)
		}
	}
	if tested != 5 {
		t.Errorf("offlineRestoreInputs names %d path variables, want 5", tested)
	}
}

// Without a named binary the check builds sovereign-ops from the checkout and
// runs what it built.
func TestOfflineRestoreBuildsSovereignOpsFromTheCheckout(t *testing.T) {
	f := offlineRestoreFake{out: drillResult("success", "")}
	fake := canaryFake{ownGetStatus: offlineRestoreStatus()}
	r := runCheck(t, "offline-restore", offlineRestoreCheck{kubectl: fake.kubectl, env: offlineRestoreEnv(t), build: f.build, drill: f.drill}, &CheckContext{RepoRoot: "/repo"})
	if r.run.Checks[0].Status != Pass {
		t.Fatalf("the check is %s: %v", r.run.Checks[0].Status, failedSteps(r))
	}
	if len(f.builds) != 1 || f.builds[0][0] != "/repo" || filepath.Base(f.builds[0][1]) != "sovereign-ops" {
		t.Fatalf("builds %v, want one build of the checkout /repo", f.builds)
	}
	if len(f.calls) != 1 || f.calls[0][0] != f.builds[0][1] {
		t.Errorf("the drill ran %v, want the built %s", f.calls, f.builds[0][1])
	}
}

func TestOfflineRestoreNeedsARegion(t *testing.T) {
	err := offlineRestoreCheck{}.Run(context.Background(), &CheckContext{}, nil)
	if err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("Run without a region = %v", err)
	}
}

// offlineRestoreHelper makes the test binary stand for sovereign-ops: it writes
// its standard output and its standard error and exits with the code asked.
// With offlineRestoreHelperTerm naming a folder it stands for a drill that
// runs until SIGTERM: it writes "ready" there once it listens for the signal
// and "cleaned" when the signal came, as sovereign-ops cleans up on it.
const (
	offlineRestoreHelper     = "SOV_G09_HELPER"
	offlineRestoreHelperTerm = "SOV_G09_HELPER_TERM"
)

func TestOfflineRestoreHelperProcess(t *testing.T) {
	code := os.Getenv(offlineRestoreHelper)
	if code == "" {
		return
	}
	if dir := os.Getenv(offlineRestoreHelperTerm); dir != "" {
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
			os.Exit(2)
		}
		select {
		case <-term:
			if err := os.WriteFile(filepath.Join(dir, "cleaned"), nil, 0o600); err != nil {
				os.Exit(2)
			}
		case <-time.After(time.Minute):
		}
	}
	fmt.Fprintln(os.Stderr, "a line on the standard error")
	fmt.Println(drillResult("failed", "the bucket holds no state"))
	n := 0
	_, _ = fmt.Sscan(code, &n)
	os.Exit(n)
}

func TestOfflineRestoreExecReturnsTheExitCodeAndTheStandardOutput(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(offlineRestoreHelper, "4")
	code, out, err := offlineRestoreExec(context.Background(), self, "-test.run=^TestOfflineRestoreHelperProcess$")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if code != 4 || strings.TrimSpace(out) != drillResult("failed", "the bucket holds no state") {
		t.Errorf("exec = %d %q", code, out)
	}
	if _, _, err := offlineRestoreExec(context.Background(), filepath.Join(t.TempDir(), "absent")); err == nil || !strings.Contains(err.Error(), "sovereign-ops did not run") {
		t.Errorf("exec of an absent binary = %v", err)
	}
	// A cancelled run is asked to stop with SIGTERM, not killed: the drill
	// gets to stop its scratch OpenBao and remove its folder, then exits.
	t.Run("a cancelled run gets SIGTERM and time to clean up", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(offlineRestoreHelper, "1")
		t.Setenv(offlineRestoreHelperTerm, dir)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			defer cancel()
			for {
				if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}()
		code, out, err := offlineRestoreExec(ctx, self, "-test.run=^TestOfflineRestoreHelperProcess$")
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "cleaned")); err != nil {
			t.Errorf("the run did not clean up before it ended: %v", err)
		}
		if code != 1 || strings.TrimSpace(out) != drillResult("failed", "the bucket holds no state") {
			t.Errorf("exec of a cancelled run = %d %q", code, out)
		}
	})
}

func TestOfflineRestoreGoBuildReportsTheFailure(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, offlineRestoreModule), 0o750); err != nil {
		t.Fatal(err)
	}
	err := offlineRestoreGoBuild(context.Background(), root, filepath.Join(root, "sovereign-ops"))
	if err == nil || !strings.HasPrefix(err.Error(), "go build in core/cmd/sovereign-ops: exit status 1: ") {
		t.Errorf("build of an empty module = %v", err)
	}
}
