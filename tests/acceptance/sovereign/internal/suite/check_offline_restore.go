package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G09 — Offline restore: the offline backup of the state key opens
// the Sovereign's state without the Sovereign's OpenBao. It reads, in the
// primary region and without writing anything, the number of resources the
// cutover recorded when it pushed the state, then runs sovereign-ops
// restore-drill off the Sovereign: a scratch OpenBao on the loopback takes the
// backup, OpenTofu reads the state from the bucket through it, the number of
// resources must be the recorded one, and the scratch OpenBao is stopped. The
// drill only reads the bucket. It runs whatever the state of the Sovereign's
// own OpenBao: the scenario stops that OpenBao before the check.
const offlineRestoreID = "SOV-G09"

const (
	offlineRestoreModule = "core/cmd/sovereign-ops"
	offlineRestoreBuild  = 5 * time.Minute
	offlineRestoreDrill  = 15 * time.Minute
	// offlineRestoreStop is how long a drill asked to stop has to clean up.
	offlineRestoreStop = 30 * time.Second
	// offlineRestoreBinary names a sovereign-ops binary already built; without
	// it the check builds one from the tree.
	offlineRestoreBinary = "SOVEREIGN_OPS"
)

// offlineRestoreNames is what the value of a drill input names: text, a file
// or folder the drill reads, or a program it starts.
type offlineRestoreNames int

const (
	offlineRestoreText offlineRestoreNames = iota
	offlineRestorePath
	offlineRestoreProgram
)

// offlineRestoreInputs are the drill's inputs the run gives through its
// environment: the variable, the flag of restore-drill, whether it is
// required, and what its value names. The key backup is the file bao unwrap
// -field=backup wrote; the bucket's credentials are a folder with the files
// access-key and secret-key.
var offlineRestoreInputs = []struct {
	env, flag string
	required  bool
	names     offlineRestoreNames
}{
	{"RESTORE_DRILL_KEY_BACKUP", "--key-backup", true, offlineRestorePath},
	{"RESTORE_DRILL_BUCKET", "--bucket", true, offlineRestoreText},
	{"RESTORE_DRILL_ENDPOINT", "--endpoint", true, offlineRestoreText},
	{"RESTORE_DRILL_BUCKET_CREDENTIALS", "--bucket-credentials", true, offlineRestorePath},
	{"RESTORE_DRILL_REGION", "--region", false, offlineRestoreText},
	{"RESTORE_DRILL_STATE_KEY", "--state-key", false, offlineRestoreText},
	{"RESTORE_DRILL_TOFU_CLI_CONFIG", "--tofu-cli-config", false, offlineRestorePath},
	{"RESTORE_DRILL_BAO", "--bao", false, offlineRestoreProgram},
	{"RESTORE_DRILL_TOFU", "--tofu", false, offlineRestoreProgram},
}

type offlineRestoreCheck struct {
	kubectl kubectlFunc
	env     func(string) string
	build   func(ctx context.Context, root, bin string) error
	drill   func(ctx context.Context, bin string, args ...string) (int, string, error)
}

func init() {
	RegisterCheck(offlineRestoreCheck{kubectl: kube.Region.Run, env: os.Getenv, build: offlineRestoreGoBuild, drill: offlineRestoreExec})
}

func (offlineRestoreCheck) ID() string { return offlineRestoreID }

func (c offlineRestoreCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var expect int
	if !checkStep(rec, offlineRestoreID, 1, "ConfigMap "+ownershipStatusNS+"/"+ownershipStatusName+" of the primary region "+region.ID+" records the state pushed and its number of resources",
		func(ev Evidence) (err error) {
			expect, err = c.recorded(ctx, region, ev)
			return err
		}) {
		return nil
	}
	var args []string
	if !checkStep(rec, offlineRestoreID, 2, "the run gives the drill its inputs: the offline key backup, the bucket, its endpoint and its credentials",
		func(ev Evidence) (err error) {
			args, err = c.inputs(ev)
			return err
		}) {
		return nil
	}
	dir, err := os.MkdirTemp("", "sov-g09-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	bin := strings.TrimSpace(c.env(offlineRestoreBinary))
	if !checkStep(rec, offlineRestoreID, 3, "sovereign-ops is at hand: the binary "+offlineRestoreBinary+" names, or built from the tree ("+offlineRestoreModule+")",
		func(ev Evidence) error {
			if bin != "" {
				ev["binary"] = bin
				return nil
			}
			if cc.RepoRoot == "" {
				return errors.New("the run names no sovereign-ops binary (" + offlineRestoreBinary + ") and has no checkout of the tree to build one")
			}
			bin = filepath.Join(dir, "sovereign-ops")
			ev["module"] = offlineRestoreModule
			bctx, cancel := context.WithTimeout(ctx, offlineRestoreBuild)
			defer cancel()
			return c.build(bctx, cc.RepoRoot, bin)
		}) {
		return nil
	}
	checkStep(rec, offlineRestoreID, 4, "sovereign-ops restore-drill opens the state with the offline backup in a scratch OpenBao and finds the recorded number of resources",
		func(ev Evidence) error {
			dctx, cancel := context.WithTimeout(ctx, offlineRestoreDrill)
			defer cancel()
			return c.run(dctx, bin, append(args, "--expect-resources", strconv.Itoa(expect)), ev)
		})
	return nil
}

// recorded reads the number of resources ownership-pivot recorded when it
// pushed the state.
func (c offlineRestoreCheck) recorded(ctx context.Context, region kube.Region, ev Evidence) (int, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", ownershipStatusNS, "get", "configmap", ownershipStatusName, "-o", "json")
	if err != nil {
		return 0, err
	}
	var cm kube.Object
	if err := json.Unmarshal(out, &cm); err != nil {
		return 0, fmt.Errorf("kubectl get configmap %s did not print JSON: %v", ownershipStatusName, err)
	}
	push, count := cm.Str("data", "pivot.state-push"), cm.Str("data", "pivot.stateResources")
	ev["pivot.state-push"], ev["pivot.stateResources"], ev["pivot.stateLineage"] = push, count, cm.Str("data", "pivot.stateLineage")
	if push != "done" {
		return 0, fmt.Errorf("the ownership pivot has not pushed the state: pivot.state-push=%q", push)
	}
	n, err := strconv.Atoi(count)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("pivot.stateResources=%q is not a number of resources", count)
	}
	return n, nil
}

// inputs turns the run's environment into the flags of restore-drill. Every
// path is made absolute against the check's working folder, and one that is
// not there is refused with its variable's name, before any folder is made;
// a program named without a separator stays a lookup on PATH.
func (c offlineRestoreCheck) inputs(ev Evidence) ([]string, error) {
	var args, missing []string
	for _, in := range offlineRestoreInputs {
		v := strings.TrimSpace(c.env(in.env))
		if v != "" && (in.names == offlineRestorePath || in.names == offlineRestoreProgram && filepath.Base(v) != v) {
			abs, err := filepath.Abs(v)
			if err == nil {
				_, err = os.Stat(abs)
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", in.env, err)
			}
			v = abs
		}
		switch {
		case v != "":
			args = append(args, in.flag, v)
			ev[in.env] = v
		case in.required:
			missing = append(missing, in.env)
		}
	}
	if len(missing) > 0 {
		return nil, errors.New("the run does not give " + strings.Join(missing, ", ") + ": the drill has no input to open the state with")
	}
	return args, nil
}

// run runs the drill and reads its result line.
func (c offlineRestoreCheck) run(ctx context.Context, bin string, args []string, ev Evidence) error {
	code, out, err := c.drill(ctx, bin, append([]string{"restore-drill"}, args...)...)
	if err != nil {
		return err
	}
	var line struct {
		Result   string   `json:"result"`
		Evidence []string `json:"evidence"`
		Error    string   `json:"error"`
	}
	text := strings.TrimSpace(out)
	last := text[strings.LastIndex(text, "\n")+1:]
	if jerr := json.Unmarshal([]byte(last), &line); jerr != nil {
		return fmt.Errorf("restore-drill exited %d and its last line is not its result: %s", code, lastLine(out))
	}
	for i, e := range line.Evidence {
		ev[fmt.Sprintf("drill.%d", i+1)] = e
	}
	ev["exit"] = strconv.Itoa(code)
	if code != 0 || line.Result != "success" {
		return fmt.Errorf("restore-drill exited %d with result %q: %s", code, line.Result, line.Error)
	}
	return nil
}

// offlineRestoreGoBuild builds sovereign-ops from the tree at root.
func offlineRestoreGoBuild(ctx context.Context, root, bin string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	cmd.Dir = filepath.Join(root, filepath.FromSlash(offlineRestoreModule))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build in %s: %v: %s", offlineRestoreModule, err, lastLine(out.String()))
	}
	return nil
}

// offlineRestoreExec runs bin with args and returns its exit code and what it
// wrote to its standard output; an error means it did not run. A run past its
// time or cancelled is asked to stop with SIGTERM, which sovereign-ops takes
// as the end of its context: the drill stops its scratch OpenBao and removes
// its folder with the bucket's credentials before it exits. Only a run that
// has not ended offlineRestoreStop later is killed.
func offlineRestoreExec(ctx context.Context, bin string, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = offlineRestoreStop
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, "", fmt.Errorf("sovereign-ops did not run: %v", err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), nil
}
