// Package file is the reader of a disk image on the local file system. Open
// serves the image read-only through nbdkit's file plugin with the readahead
// filter, on a unix socket in a private directory; an Inventory, read from a
// JSON file, plays the part of the source's change tracking. It is the reader
// of tests and of a copy from images that are already exported: it takes no
// snapshot, so the image must not change while it is read.
package file

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd"
)

const (
	defaultNbdkit       = "nbdkit"
	defaultStartTimeout = 10 * time.Second
	stopTimeout         = 10 * time.Second
	stderrTail          = 2048
)

// Reader opens the file named by the disk of a request.
type Reader struct {
	// Nbdkit is the nbdkit program; empty means "nbdkit" on the PATH.
	Nbdkit string
	// StartTimeout bounds the wait for the export to answer; zero means 10s.
	StartTimeout time.Duration
}

var _ reader.Reader = Reader{}

type export struct {
	uri    string
	size   int64
	dir    string
	cmd    *exec.Cmd
	exited chan struct{}
	stderr *tail

	once     sync.Once
	closeErr error
}

func (e *export) URI() string { return e.uri }
func (e *export) Size() int64 { return e.size }

// Open starts nbdkit on req.Disk.File and waits until the export answers.
func (r Reader) Open(ctx context.Context, req reader.OpenRequest) (reader.Export, error) {
	if req.Disk.File == "" {
		return nil, fmt.Errorf("file reader: disk %d names no file", req.Disk.Key)
	}
	path, err := filepath.Abs(filepath.Clean(req.Disk.File))
	if err != nil {
		return nil, fmt.Errorf("file reader: %w", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("file reader: %w", err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("file reader: %s is a directory", path)
	}
	prog := r.Nbdkit
	if prog == "" {
		prog = defaultNbdkit
	}
	timeout := r.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}
	dir, err := os.MkdirTemp("", "vmcopy-nbd-")
	if err != nil {
		return nil, fmt.Errorf("file reader: %w", err)
	}
	sock := filepath.Join(dir, "nbd.sock")
	e := &export{
		uri:    (&url.URL{Scheme: "nbd+unix", Path: "/", RawQuery: url.Values{"socket": {sock}}.Encode()}).String(),
		dir:    dir,
		exited: make(chan struct{}),
		stderr: &tail{max: stderrTail},
	}
	// #nosec G204 -- the program is the configured nbdkit; the arguments are an argument vector, never a shell line
	e.cmd = exec.Command(prog, "-f", "--exit-with-parent", "-r", "-U", sock, "--filter=readahead", "file", "file="+path)
	e.cmd.Stderr = e.stderr
	if err := e.cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("file reader: start %s: %w", prog, err)
	}
	var waitErr error
	go func() {
		waitErr = e.cmd.Wait()
		close(e.exited)
	}()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		c, err := nbd.Dial(ctx, e.uri, 1)
		if err == nil {
			e.size = c.Size()
			_ = c.Close()
			return e, nil
		}
		select {
		case <-e.exited:
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("file reader: %s exited before serving %s: %v: %s", prog, path, waitErr, e.stderr)
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("file reader: waiting for %s: %w", prog, ctx.Err()), e.Close())
		case <-deadline.C:
			return nil, errors.Join(fmt.Errorf("file reader: %s did not serve %s within %s: %w: %s", prog, path, timeout, err, e.stderr), e.Close())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Close stops nbdkit, first with SIGTERM, and removes the socket directory.
func (e *export) Close() error {
	e.once.Do(func() {
		select {
		case <-e.exited:
		default:
			_ = e.cmd.Process.Signal(syscall.SIGTERM)
			t := time.NewTimer(stopTimeout)
			select {
			case <-e.exited:
			case <-t.C:
				_ = e.cmd.Process.Kill()
				<-e.exited
			}
			t.Stop()
		}
		if err := os.RemoveAll(e.dir); err != nil {
			e.closeErr = fmt.Errorf("file reader: %w", err)
		}
	})
	return e.closeErr
}

// tail keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
