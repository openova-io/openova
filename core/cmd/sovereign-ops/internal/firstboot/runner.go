package firstboot

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Cmd is one external command of the first boot. Env holds the extra
// variables the command gets; Stdin feeds it. Neither is ever logged.
type Cmd struct {
	Name    string
	Args    []string
	Env     []string
	Stdin   []byte
	Capture bool // return standard output instead of writing it to the log
}

// Runner runs every external command of the first boot, so the steps run in
// tests against a fake root without root rights and without the network.
type Runner interface {
	Run(ctx context.Context, c Cmd) ([]byte, error)
	// Start starts a command that outlives the first boot.
	Start(c Cmd) error
}

type execRunner struct{ log io.Writer }

func (r execRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...) // #nosec G204 -- the fixed commands of the first boot, never a shell line built from input
	cmd.Env = append(os.Environ(), c.Env...)
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = r.log
	if c.Capture {
		cmd.Stdout = &out
	}
	cmd.Stderr = r.log
	err := cmd.Run()
	return out.Bytes(), err
}

func (r execRunner) Start(c Cmd) error {
	cmd := exec.Command(c.Name, c.Args...) // #nosec G204 -- this program itself, started again with fixed arguments
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// writeFile writes data with exactly mode, creating the parent folders.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// touch creates an empty file when it does not exist.
func touch(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return writeFile(path, nil, 0o600)
}

// shred overwrites a file with random bytes and removes it, as `shred -u`
// does; a file already gone is not an error, so a re-run continues.
func shred(path string) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY, 0) // #nosec G304 -- a file of the first boot named by the step
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err == nil {
		_, err = io.CopyN(f, rand.Reader, st.Size())
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("shred %s: %w", path, err)
	}
	return os.Remove(path)
}
