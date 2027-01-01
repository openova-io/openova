// Package runner is the program of the machine-runner image: it runs one task of the
// machine plane on one target, stores the task's files in the evidence bucket and writes
// the result document of package runresult.
//
// This version has two tasks in node mode, the task test, and the task match, which has no
// target. Task inventory writes the software inventory of the node as CycloneDX with
// Trivy, offline. Task hardening evaluates an XCCDF profile of the ComplianceAsCode
// content with oscap-chroot. Task match fetches the vulnerability database once and
// matches stored bills of materials against it with Trivy. Task test runs a passive
// profile against the target address and ports only, in the Job shape of SSH mode with no
// SSH session. Task facts, in SSH mode, signs a certificate of its own at OpenBao, opens
// an SSH session to the target that trusts only the pinned host keys, and reads the
// target's identity and operating system. Tasks inventory and hardening also run in SSH
// mode: the session trusts only the pinned host keys, a machine whose identity is not the
// one of the inventory gives IdentityMismatch and nothing is collected, the scanner runs
// in a work folder on the machine and the folder is removed before the marker is written.
// Task patch, in SSH mode, refreshes the package index, applies the updates of the chosen
// classifications, reboots when a reboot is required and allowed, proves the reboot by the
// boot marker and runs the health checks from the runner; it leaves no file on the machine.
// Every task writes a completion marker as its last step; the document says completed
// only when the marker exists, and a run whose collector did not finish stores nothing.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// Env holds the places the runner reads and writes, and the clock of the waits of a
// patch. NodeEnv gives those of the image.
type Env struct {
	HostRoot    string // the file system of the node, mounted read-only
	WorkDir     string // the memory volume; task files and markers are written here
	ContentDir  string // the ComplianceAsCode data streams, one folder per release
	BindingDir  string // the object-storage binding of the evidence bucket
	ResultFile  string // the termination-message file of the container
	Trivy       string // the trivy program
	OscapChroot string // the oscap-chroot program
	Nuclei      string // the nuclei program
	Templates   string // the signed Nuclei templates of the image
	TokenFile   string // SSH mode: the projected service-account token OpenBao logs in with
	SSHPort     int    // SSH mode: the SSH port of the target; 0 is 22
	WinRMPort   int    // winrm mode: the HTTPS remote-management port of the target; 0 is 5986
	StoreCAFile string // SSH and winrm mode: the CA of the OpenBao listener; empty trusts the system roots only
	clock       clock  // the clock of the waits of a patch; nil is the wall clock
}

// The CA of the OpenBao listener: the ConfigMap the store's CronJob writes into the
// namespace of the Jobs, the folder an SSH-mode Job mounts it at and its file. The Job
// names the file in openbao.CAFileEnv, as every other Go client of the store reads it.
const (
	StoreCAConfigMap = "openbao-listener-ca"
	StoreCADir       = "/etc/openbao-listener-ca"
	StoreCAPath      = StoreCADir + "/ca.crt"
)

// storeClient is the HTTP client of the calls to OpenBao: the shared loader of the
// listener CA (openbao.NewHTTPClient) with the dial limit of the runner.
func (e Env) storeClient() *http.Client { return openbao.NewHTTPClient(e.StoreCAFile, dialTimeout) }

// The projected service-account token of an SSH-mode Job: the folder the Job mounts it
// at and the file name of the projection. The operations controller builds the Job from
// these two, so the Job puts the token where the runner reads it.
const (
	TokenDir  = "/var/run/secrets/openova-token" //nolint:gosec // G101: the folder the token is mounted at, not a credential
	TokenName = "token"
)

// NodeEnv returns the places of a node-mode Job of the machine-runner image.
func NodeEnv() Env {
	return Env{
		HostRoot:    "/host",
		WorkDir:     "/run/machine-runner",
		ContentDir:  "/content/scap",
		BindingDir:  "/var/run/secrets/evidence-store",
		ResultFile:  "/dev/termination-log",
		Trivy:       "trivy",
		OscapChroot: "oscap-chroot",
		Nuclei:      "nuclei",
		Templates:   "/content/nuclei-templates",
		TokenFile:   TokenDir + "/" + TokenName,
		StoreCAFile: os.Getenv(openbao.CAFileEnv),
	}
}

// The files a task stores, and their evidence kinds.
const (
	FileSBOM             = "sbom.cdx.json"
	FileHardeningARF     = "hardening.arf.xml"
	FileHardeningResults = "hardening.results.json"
	KindSBOM             = "sbom"
	KindHardeningARF     = "hardening-arf"
	KindHardeningResults = "hardening-results"
	FileHardenARF        = "harden.arf.xml"
	FileHardenResults    = "harden.results.json"
	KindHardenARF        = "harden-arf"
	KindHardenResults    = "harden-results"
	FileTestSARIF        = "test.sarif.json"
	KindTestSARIF        = "test-sarif"
	FilePatchLog         = "patch.log"
	KindPatchLog         = "patch-log"
)

// Messages the runner writes. Each one starts with a fixed word that a reader can match.
const (
	MessageNoProfile    = "no-profile-for-release"
	messageNotSupported = "not-supported: "
	messageInvalid      = "invalid-arguments: "
	messageUploadFailed = "evidence-upload-failed: "
)

// file is one file a task wrote into the work folder and the run stores.
type file struct {
	kind string
	name string
}

// taskResult is what a task returns to Run.
type taskResult struct {
	outcome   runresult.Outcome
	message   string
	files     []file
	hardening *runresult.Hardening
	test      *runresult.Test
	facts     *runresult.Document // facts: the host keys, fingerprint and OS read
	patch     *runresult.Patch    // patch: the counts, written whatever the outcome
	worker    *runresult.Worker   // the worker tasks: what was read, written whatever the outcome
	// storeOnFailure stores the files of a task that failed: a patch that changed the
	// machine before it failed keeps its patch.log.
	storeOnFailure bool
}

func failed(format string, a ...any) taskResult {
	return taskResult{outcome: runresult.Failed, message: fmt.Sprintf(format, a...)}
}

func refused(message string) taskResult {
	return taskResult{outcome: runresult.Refused, message: message}
}

// Run runs one task and returns its result document. The document says completed only
// when the task's completion marker exists. Files are stored for a task that succeeded, or
// changed nothing, and completed; a failed store turns that outcome to Failed. A failed
// task stores its files only when it asks to, as a patch that changed the machine does;
// a failed store is then added to its message.
func Run(ctx context.Context, cfg Config, env Env) runresult.Document {
	var t taskResult
	switch {
	case cfg.Task == TaskMatch:
		t = match(ctx, cfg, env)
	case cfg.Task == TaskTest && cfg.Mode == ModeSSH:
		t = test(ctx, cfg, env)
	case cfg.Task == TaskFacts && cfg.Mode == ModeSSH:
		t = facts(ctx, cfg, env)
	case cfg.Task == TaskEnrol && cfg.Mode == ModeSSH:
		t = enrol(ctx, cfg, env)
	case cfg.Task == TaskInventory && cfg.Mode == ModeSSH:
		t = inventorySSH(ctx, cfg, env)
	case cfg.Task == TaskHardening && cfg.Mode == ModeSSH:
		t = hardeningSSH(ctx, cfg, env, scanEval)
	case cfg.Task == TaskHarden && cfg.Mode == ModeSSH:
		t = hardeningSSH(ctx, cfg, env, hardenEval)
	case cfg.Task == TaskPatch && cfg.Mode == ModeSSH:
		t = patchSSH(ctx, cfg, env)
	case contains(workerTasks, cfg.Task) && cfg.Mode == ModeSSH:
		t = worker(ctx, cfg, env)
	case cfg.Mode == ModeWinRM && (cfg.Task == TaskFacts || cfg.Task == TaskPatch):
		t = winrmTask(ctx, cfg, env)
	case cfg.Mode != ModeNode, cfg.Task == TaskTest:
		t = refused(messageNotSupported + "mode " + cfg.Mode)
	case cfg.Task == TaskInventory:
		t = inventory(ctx, cfg, env)
	case cfg.Task == TaskHardening:
		t = hardening(ctx, cfg, env)
	default:
		t = refused(messageNotSupported + "task " + cfg.Task)
	}
	doc := runresult.Document{Outcome: t.outcome, Message: t.message, Patch: t.patch, Worker: t.worker}
	doc.Completed = markerExists(env, cfg.Task)
	done := t.outcome == runresult.Succeeded || t.outcome == runresult.NoChange
	if done && !doc.Completed {
		t = taskResult{outcome: runresult.Incomplete, message: "completion-marker-missing"}
		doc.Outcome, doc.Message = t.outcome, t.message
	}
	stored := t.outcome == runresult.Succeeded || t.outcome == runresult.NoChange
	if !stored && !t.storeOnFailure {
		return doc
	}
	evidence, err := store(ctx, cfg, env, t.files)
	switch {
	case err != nil && stored:
		doc.Outcome, doc.Message = runresult.Failed, messageUploadFailed+err.Error()
		return doc
	case err != nil:
		doc.Message += "; " + messageUploadFailed + err.Error()
		return doc
	}
	doc.Evidence = evidence
	if t.hardening != nil {
		for _, e := range evidence {
			if e.Kind == KindHardeningResults || e.Kind == KindHardenResults {
				t.hardening.ResultsKey = e.Key
			}
		}
		doc.Hardening = t.hardening
	}
	if t.test != nil {
		for _, e := range evidence {
			if e.Kind == KindTestSARIF {
				t.test.ResultsKey = e.Key
			}
		}
		doc.Test = t.test
	}
	if t.facts != nil {
		doc.HostKeys, doc.Fingerprint, doc.OS = t.facts.HostKeys, t.facts.Fingerprint, t.facts.OS
	}
	return doc
}

// Main reads the arguments, runs the task and writes the result document to the
// termination-message file and to stdout. It returns the exit code: 0 for the outcomes
// Succeeded and NoChange, 1 for every other outcome.
func Main(ctx context.Context, args []string, env Env, stdout, stderr io.Writer) int {
	var doc runresult.Document
	cfg, err := ParseArgs(args)
	if err != nil {
		doc = runresult.Document{Outcome: runresult.Refused, Message: messageInvalid + err.Error()}
	} else {
		doc = Run(ctx, cfg, env)
	}
	out, err := runresult.Encode(doc)
	if err != nil {
		doc = runresult.Document{Outcome: runresult.Failed, Message: "result-not-encoded: " + err.Error()}
		out, _ = runresult.Encode(doc)
	}
	if env.ResultFile != "" {
		if err := os.WriteFile(env.ResultFile, out, 0o600); err != nil {
			_, _ = fmt.Fprintf(stderr, "machine-runner: the result file was not written: %v\n", err)
		}
	}
	_, _ = fmt.Fprintln(stdout, string(out))
	if doc.Outcome == runresult.Succeeded || doc.Outcome == runresult.NoChange {
		return 0
	}
	return 1
}

// markerPath is the completion marker of a task.
func markerPath(env Env, task string) string {
	return filepath.Join(env.WorkDir, task+".completed")
}

// writeMarker is the last step of every task.
func writeMarker(env Env, task string) error {
	return os.WriteFile(markerPath(env, task), []byte(task+"\n"), 0o600)
}

func markerExists(env Env, task string) bool {
	if task == "" {
		return false
	}
	info, err := os.Stat(markerPath(env, task))
	return err == nil && info.Mode().IsRegular()
}

// collect runs one collector program. It returns nil when the program exits with one of
// the codes in ok. A program stopped by a signal gives Incomplete; a run whose context
// ended gives Cancelled; any other exit gives Failed with the end of the program's
// error output.
func collect(ctx context.Context, extraEnv []string, ok []int, program string, args ...string) *taskResult {
	return collectTo(ctx, io.Discard, extraEnv, ok, program, args...)
}

// collectTo is collect with the program's standard output written to stdout.
func collectTo(ctx context.Context, stdout io.Writer, extraEnv []string, ok []int, program string, args ...string) *taskResult {
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // the program is a fixed path of Env; every argument was checked by ParseArgs
	cmd.Env = append(os.Environ(), extraEnv...)
	var stderr tail
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	name := filepath.Base(program)
	if ctx.Err() != nil {
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled while " + name + " ran"}
	}
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return &taskResult{outcome: runresult.Failed, message: name + " did not start: " + err.Error()}
	}
	code := exit.ExitCode()
	if code < 0 {
		return &taskResult{outcome: runresult.Incomplete, message: name + " was stopped: " + exit.String()}
	}
	if containsInt(ok, code) {
		return nil
	}
	msg := fmt.Sprintf("%s exited %d", name, code)
	if s := strings.TrimSpace(stderr.String()); s != "" {
		msg += ": " + s
	}
	return &taskResult{outcome: runresult.Failed, message: msg}
}

func containsInt(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

// tail keeps the last 512 bytes written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 512 {
		t.b = t.b[len(t.b)-512:]
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.ToValidUTF8(string(t.b), "") }
