package runner

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stopShells are the shells of this machine that stand for the sh of a scanned one: dash on
// Debian and Ubuntu, bash on the Red Hat family.
func stopShells(t *testing.T) []string {
	t.Helper()
	var found []string
	for _, name := range []string{"dash", "bash"} {
		if path, err := exec.LookPath(name); err == nil {
			// A shell called by the name sh keeps to POSIX, as on the scanned machine.
			link := filepath.Join(t.TempDir(), "sh")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}
			found = append(found, link)
		}
	}
	if len(found) == 0 {
		t.Fatal("neither dash nor bash is on this machine")
	}
	return found
}

// startStoppable starts args under stopScript as the machine does, with an input that stays
// open until the returned writer is closed.
func startStoppable(t *testing.T, shell string, args ...string) (*exec.Cmd, io.WriteCloser, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(shell, append([]string{"-c", stopScript, "sh"}, args...)...) //nolint:gosec // the wrapper under test with the commands of the test
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, in, stderr
}

// A command that ends by itself ends the wrapper although the input is still open, with its
// own exit status, or the signal that ended it, and nothing but its own words on stderr.
func TestStopScriptPassesTheEndOfTheCommandOn(t *testing.T) {
	for _, shell := range stopShells(t) {
		for _, c := range []struct {
			script string
			code   int
			signal syscall.Signal
			stderr string
		}{
			{script: "exit 0"},
			{script: "echo words >&2; exit 3", code: 3, stderr: "words\n"},
			{script: "exit 124", code: 124},
			{script: "kill -s KILL $$", code: -1, signal: syscall.SIGKILL},
		} {
			cmd, in, stderr := startStoppable(t, shell, "sh", "-c", c.script)
			_ = cmd.Wait()
			_ = in.Close()
			ws := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if cmd.ProcessState.ExitCode() != c.code || (c.signal != 0 && ws.Signal() != c.signal) {
				t.Errorf("%q ended with %v, want code %d signal %v", c.script, cmd.ProcessState, c.code, c.signal)
			}
			if stderr.String() != c.stderr {
				t.Errorf("%q: stderr %q, want %q", c.script, stderr, c.stderr)
			}
		}
	}
}

// When the input ends, the wrapper ends the command and returns only once no process of it
// is left, also when the command ignores TERM. So nothing can write after it returned.
func TestStopScriptEndsTheCommandWhenItsInputEnds(t *testing.T) {
	// The processes a KILL orphans come to this test, which collects them as the init of a
	// machine does; the first process of a job container may not.
	const setChildSubreaper = 36
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, setChildSubreaper, 1, 0); errno != 0 {
		t.Fatalf("prctl: %v", errno)
	}
	t.Cleanup(func() { _, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, setChildSubreaper, 0, 0) })
	for _, shell := range stopShells(t) {
		for name, trap := range map[string]string{"ends at TERM": "", "ignores TERM": `trap "" TERM; `} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				ready, written := filepath.Join(dir, "group"), filepath.Join(dir, "written")
				// The parent of the inner shell is timeout, which leads the process group.
				script := trap + `echo "$PPID" > "$1.new" && mv "$1.new" "$1"; while :; do echo x >> "$2"; sleep 0.1; done`
				cmd, in, stderr := startStoppable(t, shell, "timeout", "60", "sh", "-c", script, "sh", ready, written)
				group := waitForGroup(t, ready)
				// A group that has ended is not signalled: its number may belong to another program.
				gone := false
				t.Cleanup(func() {
					if !gone {
						_ = syscall.Kill(-group, syscall.SIGKILL)
					}
				})
				stop := make(chan struct{})
				defer close(stop)
				go collectOrphans(group, stop)

				if err := in.Close(); err != nil {
					t.Fatal(err)
				}
				_ = cmd.Wait()
				err := syscall.Kill(-group, 0)
				gone = errors.Is(err, syscall.ESRCH)
				if !gone {
					t.Errorf("the wrapper returned while a process of the command was left: %v", err)
				}
				if cmd.ProcessState.Success() {
					t.Error("a stopped command ended with success")
				}
				if stderr.Len() != 0 {
					t.Errorf("stderr %q", stderr)
				}
			})
		}
	}
}

// waitForGroup reads the process group that the command wrote once it was at work.
func waitForGroup(t *testing.T, file string) int {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b, err := os.ReadFile(file); err == nil { //nolint:gosec // a file of the test folder
			group, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || group < 2 {
				t.Fatalf("process group %q", b)
			}
			return group
		}
	}
	t.Fatal("the command did not start")
	return 0
}

// collectOrphans takes the exit status of the orphans of one process group until stop.
func collectOrphans(group int, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(10 * time.Millisecond):
			_, _ = syscall.Wait4(-group, nil, syscall.WNOHANG, nil)
		}
	}
}

// The end of the connection does not reach a command under finishScript: with the pipes of
// the session closed it still writes its output and comes to its end.
func TestFinishScriptOutlivesTheConnection(t *testing.T) {
	for _, shell := range stopShells(t) {
		dir := t.TempDir()
		ready, finish, done := filepath.Join(dir, "group"), filepath.Join(dir, "finish"), filepath.Join(dir, "done")
		script := `echo "$PPID" > "$1.new" && mv "$1.new" "$1"
while ! test -e "$2"; do sleep 0.02; done
/bin/echo output && /bin/echo words >&2 && echo done > "$3"`
		cmd := exec.Command(shell, "-c", finishScript, "sh", filepath.Join(dir, "log"), //nolint:gosec // the wrapper under test
			"timeout", "60", "sh", "-c", script, "sh", ready, finish, done)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitForGroup(t, ready)
		for _, pipe := range []io.Closer{in, stdout, stderr} {
			if err := pipe.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(finish, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		if _, err := os.Stat(done); err != nil {
			t.Errorf("%s: the command did not come to its end: %v", shell, err)
		}
	}
}

// finishScript gives the exit status of the command and its error output, and no more.
func TestFinishScriptPassesTheEndOfTheCommandOn(t *testing.T) {
	for _, shell := range stopShells(t) {
		for _, code := range []int{0, 2, 124} {
			cmd := exec.Command(shell, "-c", finishScript, "sh", filepath.Join(t.TempDir(), "log"), //nolint:gosec // the wrapper under test
				"sh", "-c", "echo output; echo words >&2; exit "+strconv.Itoa(code))
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			_ = cmd.Run()
			if cmd.ProcessState.ExitCode() != code || stderr.String() != "words\n" || stdout.Len() != 0 {
				t.Errorf("ended with %v, stdout %q, stderr %q, want code %d and the words", cmd.ProcessState, &stdout, &stderr, code)
			}
		}
	}
}
