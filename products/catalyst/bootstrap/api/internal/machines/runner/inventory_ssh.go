package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The bounds of a scan in SSH mode. The scanner runs on the machine under timeout(1)
// for scanBudget; the work folder is removed within cleanupBudget, even when the run
// was cancelled; a file larger than maxFetch is not fetched.
const (
	scanBudget    = 20 * time.Minute
	cleanupBudget = time.Minute
	maxFetch      = 256 << 20
	exitTimedOut  = 124 // the exit status of timeout(1) when the budget ran out
)

// scanBudgetSeconds is scanBudget as the argument of timeout(1).
var scanBudgetSeconds = strconv.Itoa(int(scanBudget / time.Second))

// scanDirCommand makes the work folder of a scan in the home of catalyst-ops, not in
// /tmp: a hardened machine mounts /tmp and /var/tmp without exec. mktemp makes it 0700.
const scanDirCommand = `mktemp -d "$HOME/machine-runner.XXXXXXXX"`

// scanDirRE is the shape of the folder mktemp gives.
var scanDirRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]*/machine-runner\.[A-Za-z0-9]+$`)

// scanSession is the SSH session of one scan and the work folder it made on the machine.
// A session over HTTPS remote management (winrm mode) sets remote instead of client.
type scanSession struct {
	client *ssh.Client
	remote remoteShell
	dir    string
}

// remoteShell runs one command on a machine that is not reached over SSH.
type remoteShell interface {
	run(ctx context.Context, command string, stdin io.Reader, stdout io.Writer) (int, string, error)
	close() error
}

// close ends the session.
func (s *scanSession) close() error {
	if s.remote != nil {
		return s.remote.close()
	}
	return s.client.Close()
}

// openScan opens the SSH session of a scan. A scan trusts only the pinned host keys: with
// none pinned it is refused before any certificate is signed. A machine whose
// fingerprint is not the one of the inventory gives IdentityMismatch, and nothing is
// collected. The session then makes the work folder of the scan on the machine.
func openScan(ctx context.Context, cfg Config, env Env) (*scanSession, *taskResult) {
	if len(cfg.PinnedHostKeys) == 0 {
		t := refused("no-pinned-host-key: a scan trusts only the pinned host keys of the machine")
		return nil, &t
	}
	signer, _, err := certificate(ctx, cfg, env)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &taskResult{outcome: runresult.Cancelled, message: "cancelled while the certificate was signed"}
		}
		return nil, &taskResult{outcome: runresult.AuthFailed, message: "the certificate was not signed: " + err.Error()}
	}
	client, t := dial(ctx, cfg, env, signer, &hostKeyCheck{pins: cfg.PinnedHostKeys})
	if t != nil {
		return nil, t
	}
	fail := func(t taskResult) (*scanSession, *taskResult) {
		_ = client.Close()
		return nil, &t
	}
	fp, _ := readFacts(ctx, sshCommander{client})
	if ctx.Err() != nil {
		return fail(taskResult{outcome: runresult.Cancelled, message: "cancelled while the identity of the machine was read"})
	}
	if compared, mismatch := CompareFingerprint(cfg.ExpectedFingerprint, fp); mismatch || (cfg.ExpectedFingerprint != nil && !compared) {
		return fail(taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + cfg.Address +
			" does not report the fingerprint the inventory knows; nothing was collected"})
	}
	// A cancel waits for the name of the folder: only a folder with a name can be removed.
	mctx, cancel := outlive(ctx, stopBudget)
	defer cancel()
	out, err := sshCommander{client}.output(mctx, scanDirCommand)
	dir := strings.TrimSpace(out)
	named := scanDirRE.MatchString(dir) && filepath.Clean(dir) == dir
	s := &scanSession{client: client, dir: dir}
	switch {
	case ctx.Err() != nil:
		t := &taskResult{outcome: runresult.Cancelled, message: "cancelled while the work folder was made"}
		if err == nil && named {
			return nil, s.end(ctx, t)
		}
		t.message += "; the machine did not give its name, so an empty work folder may be left there"
		return fail(*t)
	case err != nil:
		return fail(failed("the work folder was not made on the machine: %v", err))
	case !named:
		return fail(failed("the work folder made on the machine has an unexpected name: %q", dir))
	}
	return s, nil
}

// path is the path of a file of the work folder on the machine.
func (s *scanSession) path(name string) string { return s.dir + "/" + name }

// run runs one command on the machine with stdin and stdout and returns its exit status
// and the end of its error output. A command stopped by a signal, or that gave no exit
// status, returns an error.
func (s *scanSession) run(ctx context.Context, command string, stdin io.Reader, stdout io.Writer) (int, string, error) {
	if s.remote != nil {
		return s.remote.run(ctx, command, stdin, stdout)
	}
	sess, err := s.client.NewSession()
	if err != nil {
		return -1, "", err
	}
	defer func() { _ = sess.Close() }()
	var stderr tail
	sess.Stdin, sess.Stdout, sess.Stderr = stdin, stdout, &stderr
	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	select {
	case <-ctx.Done():
		return -1, "", ctx.Err()
	case err := <-done:
		var exit *ssh.ExitError
		switch {
		case err == nil:
			return 0, strings.TrimSpace(stderr.String()), nil
		case errors.As(err, &exit) && exit.Signal() == "":
			return exit.ExitStatus(), strings.TrimSpace(stderr.String()), nil
		case errors.As(err, &exit):
			return -1, "", fmt.Errorf("stopped by the signal %s", exit.Signal())
		}
		return -1, "", err
	}
}

// step runs one command of a scan. It returns nil when the command exits with one of the
// codes in ok. A run whose context ended gives Cancelled; a command that did not finish
// gives Incomplete; a scanner that ran out of its budget gives Timeout; any other exit
// gives Failed with the end of the command's error output.
func (s *scanSession) step(ctx context.Context, what, command string, stdin io.Reader, stdout io.Writer, ok ...int) *taskResult {
	code, stderr, err := s.run(ctx, command, stdin, stdout)
	return verdict(ctx, what, code, stderr, err, ok)
}

// verdict is the result of a step whose command ended with code, or did not end and gave err.
func verdict(ctx context.Context, what string, code int, stderr string, err error, ok []int) *taskResult {
	switch {
	case ctx.Err() != nil:
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled during " + what}
	case err != nil:
		return &taskResult{outcome: runresult.Incomplete, message: what + " did not finish: " + err.Error()}
	case containsInt(ok, code):
		return nil
	case code == exitTimedOut:
		return &taskResult{outcome: runresult.Timeout, message: what + " ran out of its budget of " + scanBudget.String()}
	}
	msg := fmt.Sprintf("%s exited %d", what, code)
	if stderr != "" {
		msg += ": " + stderr
	}
	return &taskResult{outcome: runresult.Failed, message: msg}
}

// put writes one file into the work folder on the machine; an executable one gets 0700.
func (s *scanSession) put(ctx context.Context, name string, content io.Reader, executable bool) *taskResult {
	command := "umask 077 && cat > " + shellWord(s.path(name))
	if executable {
		command += " && chmod 0700 " + shellWord(s.path(name))
	}
	return s.writingStep(ctx, "the copy of "+name, command, content, 0)
}

// fetch reads one file of the work folder on the machine into the work folder of the run.
// The scanner wrote it as root, so it is read with sudo.
func (s *scanSession) fetch(ctx context.Context, name string, env Env) *taskResult {
	root, err := os.OpenRoot(env.WorkDir)
	if err != nil {
		t := failed("the work folder of the run cannot be opened: %v", err)
		return &t
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t := failed("%s cannot be written: %v", name, err)
		return &t
	}
	w := &boundedWriter{w: f}
	t := s.step(ctx, "the fetch of "+name, "sudo -n cat -- "+shellWord(s.path(name)), nil, w, 0)
	closeErr := f.Close()
	switch {
	case t != nil:
		return t
	case w.over:
		t := failed("%s on the machine is larger than %d MiB", name, maxFetch>>20)
		return &t
	case w.err != nil:
		t := failed("%s was not written: %v", name, w.err)
		return &t
	case closeErr != nil:
		t := failed("%s was not written: %v", name, closeErr)
		return &t
	}
	return nil
}

// end removes the work folder from the machine and closes the session. The folder is
// removed even when the run was cancelled, and after every command that writes into it has
// ended (writingStep). A folder that was not removed turns a scan
// that succeeded so far into Failed, and is named in the message of any other result.
func (s *scanSession) end(ctx context.Context, t *taskResult) *taskResult {
	defer func() { _ = s.client.Close() }()
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupBudget)
	defer cancel()
	dir := shellWord(s.dir)
	r := s.step(cctx, "the removal", "sudo -n rm -rf -- "+dir+" && test ! -e "+dir, nil, nil, 0)
	if r == nil {
		return t
	}
	message := "the work folder " + s.dir + " was not removed from the machine: " + r.message
	if t == nil {
		f := failed("%s", message)
		return &f
	}
	t.message += "; " + message
	return t
}

// boundedWriter writes up to maxFetch bytes and drops the rest, so that the command
// writing to it always finishes; over says that it dropped something.
type boundedWriter struct {
	w    io.Writer
	n    int64
	over bool
	err  error
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	switch {
	case b.over || b.err != nil:
	case b.n+int64(len(p)) > maxFetch:
		b.over = true
	default:
		b.n += int64(len(p))
		_, b.err = b.w.Write(p)
	}
	return len(p), nil
}

// shellWord quotes one word for the shell of the machine.
func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// shellLine quotes each word of a command line.
func shellLine(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = shellWord(w)
	}
	return strings.Join(quoted, " ")
}

// trivyArgs is the command line of the inventory on the machine, under timeout(1) with
// budget seconds, with the trivy program, its cache and its output in the work folder
// dir, which is not inventoried. The playbook inventory.yml runs the same command line.
func trivyArgs(dir, budget string) []string {
	return []string{"timeout", budget, dir + "/trivy", "rootfs", "--format", "cyclonedx",
		"--skip-db-update", "--offline-scan", "--skip-dirs", dir, "--cache-dir", dir + "/cache",
		"--output", dir + "/" + FileSBOM, "/"}
}

// inventorySSH writes the software inventory of a machine reached over SSH as CycloneDX.
// It copies the trivy program of the image into the work folder on the machine, runs it
// as root, offline, under a time budget, fetches the inventory and removes the folder.
// The completion marker is written only once the folder is gone.
func inventorySSH(ctx context.Context, cfg Config, env Env) taskResult {
	program, err := exec.LookPath(env.Trivy)
	if err != nil {
		return failed("the trivy program is not in the image: %v", err)
	}
	bin, err := os.DirFS(filepath.Dir(program)).Open(filepath.Base(program))
	if err != nil {
		return failed("the trivy program cannot be read: %v", err)
	}
	defer func() { _ = bin.Close() }()
	s, t := openScan(ctx, cfg, env)
	if t != nil {
		return *t
	}
	t = s.put(ctx, "trivy", bin, true)
	if t == nil {
		command := stoppable("env " + shellLine(trivyEnv) + " " + shellLine(trivyArgs(s.dir, scanBudgetSeconds)))
		t = s.writingStep(ctx, "trivy", command, nil, 0)
	}
	if t == nil {
		t = s.fetch(ctx, FileSBOM, env)
	}
	if t = s.end(ctx, t); t != nil {
		return *t
	}
	return finishInventory(env)
}

// finishInventory checks that the inventory in the work folder is CycloneDX and writes the
// completion marker.
func finishInventory(env Env) taskResult {
	data, err := fsRead(env.WorkDir, FileSBOM)
	if err != nil {
		return failed("trivy wrote no %s", FileSBOM)
	}
	if !isCycloneDX(data) {
		return failed("%s is not a CycloneDX document", FileSBOM)
	}
	if err := writeMarker(env, TaskInventory); err != nil {
		return failed("the completion marker was not written: %v", err)
	}
	return taskResult{outcome: runresult.Succeeded, files: []file{{KindSBOM, FileSBOM}}}
}

// fsRead reads one file of a folder.
func fsRead(dir, name string) ([]byte, error) {
	f, err := os.DirFS(dir).Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
