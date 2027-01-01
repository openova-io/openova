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
	"sync"
	"syscall"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Who removes a record (store.Removal.By).
const (
	ByWipe    = "wipe"     // a person asked for it
	ByCleanUp = "clean-up" // the janitor destroys what a failed deployment left
)

// ErrRuns: another removal of the record runs. ErrOver: the record on disk says
// that another process ended the deployment. ErrMoved: another process had a wipe
// of it since this one read the record. In each case the caller removes nothing.
var (
	ErrRuns  = errors.New("a removal of this deployment is running")
	ErrOver  = errors.New("another process has ended this deployment")
	ErrMoved = errors.New("another process has had a wipe of this deployment since its record was read here")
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
	return lock(st, id, false)
}

// Wait is Lock for a start that goes on with a removal: while another process
// still holds it, Wait returns once that one gave it back or ended.
func Wait(st *store.Store, id string) (release func(), err error) {
	return lock(st, id, true)
}

// here are the locks this process holds. hereMu is held from the taking of a lock
// until it stands in here: Elsewhere never takes one of this process for another's.
var (
	hereMu sync.Mutex
	here   = map[holding]bool{}
)

type holding struct {
	st *store.Store
	id string
}

// Elsewhere reports whether another process (another store on the same folder)
// removes record id now: the record is that one's, no copy of it is saved here.
func Elsewhere(st *store.Store, id string) bool {
	if st == nil {
		return false
	}
	hereMu.Lock()
	defer hereMu.Unlock()
	if here[holding{st, id}] {
		return false
	}
	// The file is there only while a removal runs, or after one was cut off.
	f, err := os.Open(filepath.Join(st.Dir(), "."+filepath.Base(id)+".removal"))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return errors.Is(flock(f, syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

func lock(st *store.Store, id string, wait bool) (release func(), err error) {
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
		if wait {
			err = flock(f, syscall.LOCK_EX)
		}
		mine := false
		if err == nil {
			mine, err = take(f, path, holding{st, id})
		}
		if mine {
			return func() {
				hereMu.Lock()
				defer hereMu.Unlock()
				_ = os.Remove(path)
				_ = f.Close()
				delete(here, holding{st, id})
			}, nil
		}
		// A shared lock is another's look (Elsewhere), over at once: only a removal keeps a look out as well.
		runs := errors.Is(err, syscall.EWOULDBLOCK)
		if runs && flock(f, syscall.LOCK_SH|syscall.LOCK_NB) == nil {
			runs, err = false, nil
		}
		_ = f.Close()
		if runs {
			rec, _ := st.Load(id) // unreadable: the answer names no one
			return nil, fmt.Errorf("%w: %s", ErrRuns, Running(rec.Removal))
		}
		if err != nil {
			return nil, fmt.Errorf("the removal lock: %w", err)
		}
	}
}

// take takes the lock on f without waiting and notes it in here. It is false for
// a file that the holder before took away: a lock on that one is nobody's.
func take(f *os.File, path string, as holding) (mine bool, err error) {
	hereMu.Lock()
	defer hereMu.Unlock()
	if err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, err
	}
	held, err := f.Stat()
	if err != nil {
		return false, nil
	}
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(held, now) {
		return false, nil
	}
	here[as] = true
	return true, nil
}

func flock(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Over returns ErrOver when the record on disk is released or wiped and the
// caller, who knows it with another status, has not heard of that, and ErrMoved
// when another process wrote the record since and a wipe was ordered for it: the
// caller judged a copy from before. Asked with the lock held. A record that cannot
// be read says nothing.
func Over(st *store.Store, id, status string) error {
	if st == nil {
		return nil
	}
	rec, err := st.Load(id)
	switch {
	case err != nil:
		return nil
	case rec.Status != status && (rec.Status == store.StatusReleased || rec.Status == "wiped"):
		return fmt.Errorf("%w: its record says %q", ErrOver, rec.Status)
	case rec.WipeOrder != nil && st.Moved(id):
		return fmt.Errorf("%w: it says %q now", ErrMoved, rec.Status)
	}
	return nil
}

// Refuse answers a wipe that must not begin because of err, and reports whether it did.
func Refuse(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrRuns):
		http.Error(w, "wipe already in progress for this deployment, nothing was started: "+strings.TrimPrefix(err.Error(), ErrRuns.Error()+": ")+"; wait for its end", http.StatusConflict)
	case errors.Is(err, ErrOver), errors.Is(err, ErrMoved):
		http.Error(w, "nothing was destroyed: "+err.Error()+"; read the list of deployments again", http.StatusConflict)
	default:
		http.Error(w, "the wipe could not be saved to the deployment record, nothing was destroyed; run it again", http.StatusInternalServerError)
	}
	return true
}
