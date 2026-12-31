// Package removal holds what every removal of a deployment asks before it
// destroys anything: is the record that of the installation this program runs on
// (own.go), and does a removal of the same record run already, here or in another
// process on the same store (this file).
//
// A removal holds a lock on a file beside the record for as long as it runs. The
// kernel gives the lock back when its process ends, however it ends, so a record
// whose removal was cut off by a restart can be removed again at once, and no
// clock decides whether a removal still runs. The record itself says who removes
// and since when (store.Removal), so that another process can name it.
//
// The lock holds between all processes that mount the store's volume on one
// machine. The volume is attached to one machine at a time (ReadWriteOnce).
package removal

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Who removes a record (store.Removal.By).
const (
	ByWipe    = "wipe"     // a person asked for it
	ByCleanUp = "clean-up" // the janitor destroys what a failed deployment left
)

// ErrRuns: another removal of the record runs. ErrOver: the record on disk says
// that another process ended the deployment. In both cases the caller removes nothing.
var (
	ErrRuns = errors.New("a removal of this deployment is running")
	ErrOver = errors.New("another process has ended this deployment")
)

// Running says in plain words what run does to the record; nil is a removal that
// has not written who it is.
func Running(run *store.Removal) string {
	switch {
	case run == nil:
		return "another removal of this deployment is running"
	case run.By == ByCleanUp:
		return "the clean-up is removing from the cloud what this deployment left, since " + run.Since.UTC().Format("2006-01-02 15:04 MST")
	default:
		return "a wipe of this deployment is running, since " + run.Since.UTC().Format("2006-01-02 15:04 MST")
	}
}

// Lock takes the removal of record id for the caller until release is called.
// While another holds it the error is ErrRuns and names what runs. Any other error
// means that nobody can tell whether a removal runs: the caller removes nothing.
// Without a store there is no other process to meet.
func Lock(st *store.Store, id string) (release func(), err error) {
	if st == nil {
		return func() {}, nil
	}
	if id == "" || id != filepath.Base(id) || id == "." || id == ".." {
		return nil, fmt.Errorf("the removal lock: invalid deployment id %q", id)
	}
	path := filepath.Join(st.Dir(), "."+id+".removal")
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- the id is a plain file name, checked above
		if err != nil {
			return nil, fmt.Errorf("the removal lock: %w", err)
		}
		switch err := flock(f); {
		case errors.Is(err, syscall.EWOULDBLOCK):
			_ = f.Close()
			rec, _ := st.Load(id) // unreadable: the answer names no one
			return nil, fmt.Errorf("%w: %s", ErrRuns, Running(rec.Removal))
		case err != nil:
			_ = f.Close()
			return nil, fmt.Errorf("the removal lock: %w", err)
		}
		// The holder before took the file away: a lock on that one is nobody's.
		if held, err := f.Stat(); err == nil {
			if now, err := os.Stat(path); err == nil && os.SameFile(held, now) {
				return func() { _ = os.Remove(path); _ = f.Close() }, nil
			}
		}
		_ = f.Close()
	}
}

func flock(f *os.File) error {
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Over returns ErrOver when the record on disk is released or wiped and the
// caller, who knows it with another status, has not heard of that. Asked with the
// lock held. A record that cannot be read says nothing.
func Over(st *store.Store, id, status string) error {
	if st == nil {
		return nil
	}
	rec, err := st.Load(id)
	if err != nil || rec.Status == status || (rec.Status != store.StatusReleased && rec.Status != "wiped") {
		return nil
	}
	return fmt.Errorf("%w: its record says %q", ErrOver, rec.Status)
}

// Refuse answers a wipe that must not begin because of err, and reports whether it did.
func Refuse(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrRuns):
		http.Error(w, "wipe already in progress for this deployment, nothing was started: "+strings.TrimPrefix(err.Error(), ErrRuns.Error()+": ")+"; wait for its end", http.StatusConflict)
	case errors.Is(err, ErrOver):
		http.Error(w, "nothing was destroyed: "+err.Error()+"; read the list of deployments again", http.StatusConflict)
	default:
		http.Error(w, "the wipe could not be saved to the deployment record, nothing was destroyed; run it again", http.StatusInternalServerError)
	}
	return true
}
