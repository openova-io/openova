package notifycallers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// removalsDir holds, below the deployment records, one note for each removal
// that has begun and not ended. The store reads no directory there.
const removalsDir = "removals"

// note is what is left of a removal. It is on the volume before anything is
// removed and goes when nothing is left, so an interrupted removal is taken up
// after a restart (Resume). Every step may be repeated.
type note struct {
	ID string `json:"id"`
	// Right: the service may still hold the child's registration.
	Right bool `json:"right"`
	// Record: the child's files and its record go too.
	Record bool `json:"record"`
}

// removal is a note with what settles it: rounds that begin with a request, with
// the end of the files (End) or, after a failure, with the end of a pause.
// Between two rounds nothing runs. mu of removals guards it.
type removal struct {
	note
	noted  bool         // the note is on the volume
	asked  int          // counts the requests: a step begun before the last one settles nothing
	finish func() error // removes the files and the record; nil while the caller of Begin does it
	ended  func()       // told after each removal of the right that the service confirmed; nil when nobody asked
	busy   bool         // a round runs
	again  bool         // what the round that runs may not have seen: another one follows at once
	try    int          // the rounds that failed since the last request
	retry  *time.Timer  // the pause after a failure, else nil
}

var removals = struct {
	mu  sync.Mutex
	run map[string]*removal // by the path of the note
}{run: map[string]*removal{}}

func (r Registrar) notePath(id string) string {
	if r.Records == "" {
		return id
	}
	return filepath.Join(r.Records, removalsDir, id+".json")
}

// Removing reports whether a removal of the child has begun and not ended.
func (r Registrar) Removing(id string) bool {
	removals.mu.Lock()
	defer removals.mu.Unlock()
	if removals.run[r.notePath(id)] != nil {
		return true
	}
	if r.Records == "" {
		return false
	}
	_, err := os.Lstat(r.notePath(id))
	return err == nil
}

// RemovingRecord reports whether the child is being removed as a whole (Begin):
// nothing may be started or stored for it any more, also after a restart.
func (r Registrar) RemovingRecord(id string) bool {
	removals.mu.Lock()
	defer removals.mu.Unlock()
	if run := removals.run[r.notePath(id)]; run != nil {
		return run.Record
	}
	n, err := r.readNote(id)
	return err == nil && n.Record
}

// Remove takes the child's right to send away and returns at once. The child
// is gone (Child.Gone) before the call, so no registration writes after it. It
// is repeated until the service has taken it, also after a restart. It replaces
// a removal of the whole record that has not ended: the wipe that asks for it
// needs the record.
func (r Registrar) Remove(id string) { r.remove(id, nil) }

// remove is Remove that calls ended, outside every lock of this package, once
// the service holds no caller of the child. A process that ends before that
// forgets ended: who needs it asks again after a restart.
func (r Registrar) remove(id string, ended func()) {
	if err := r.open(id, false, ended); err != nil {
		r.Log.Error("the note of a removal could not be written; it is tried again with the removal", "id", id, "err", err)
	}
}

// Begin notes that the child is removed as a whole and starts to take its right
// away. Nothing may be removed when it fails. The caller then removes the files
// and the record and calls End.
func (r Registrar) Begin(id string) error { return r.open(id, true, nil) }

// End says how the removal of the files and the record went: finish is nil when
// they are gone, else it is repeated until it succeeds.
func (r Registrar) End(id string, finish func() error) {
	removals.mu.Lock()
	defer removals.mu.Unlock()
	run := removals.run[r.notePath(id)]
	if run == nil || !run.Record {
		return
	}
	run.Record, run.finish = finish != nil, finish
	r.ask(run)
}

// Resume takes up every removal a previous process left, and gives the children
// whose files and record are still to be removed: the caller calls End for each.
func (r Registrar) Resume() (records []string) {
	if r.Records == "" {
		return nil
	}
	dir := filepath.Join(r.Records, removalsDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.Log.Error("the removals that have not ended could not be read", "err", err)
	}
	removals.mu.Lock()
	defer removals.mu.Unlock()
	for _, e := range entries {
		id, isNote := strings.CutSuffix(e.Name(), ".json")
		if !isNote || strings.HasPrefix(id, ".") {
			_ = os.Remove(filepath.Join(dir, e.Name())) // a write that was cut off
			continue
		}
		n, err := r.readNote(id)
		if err != nil {
			r.Log.Error("the note of a removal could not be read; ask for the removal again", "id", id, "err", err)
			continue
		}
		if removals.run[r.notePath(id)] == nil {
			run := &removal{note: n, noted: true}
			removals.run[r.notePath(id)] = run
			r.ask(run)
		}
		if n.Record {
			records = append(records, id)
		}
	}
	return records
}

// open notes a removal and begins it, or gives the one that has begun the new
// request. That one keeps its ended unless the new request brings its own.
func (r Registrar) open(id string, record bool, ended func()) error {
	removals.mu.Lock()
	defer removals.mu.Unlock()
	n := note{ID: id, Record: record, Right: OwnService() != nil}
	run := removals.run[r.notePath(id)]
	if run != nil {
		n.Right = n.Right || run.Right
	} else if old, err := r.readNote(id); err == nil {
		n.Right = n.Right || old.Right
	}
	if run == nil && !n.Right && !record {
		return nil // no service here, so no right
	}
	err := r.writeNote(n)
	if err != nil && record {
		return err
	}
	if run == nil {
		run = &removal{}
		removals.run[r.notePath(id)] = run
	}
	run.note, run.noted, run.finish = n, err == nil, nil
	if ended != nil {
		run.ended = ended
	}
	run.asked++
	r.ask(run)
	return err
}

// ask begins a round at once, also in the pause after a failure. A round that
// runs is followed by another. The caller holds removals.mu.
func (r Registrar) ask(run *removal) {
	if run.retry != nil {
		run.retry.Stop()
		run.retry = nil
	}
	run.try = 0
	if run.busy {
		run.again = true
		return
	}
	run.busy = true
	go r.settle(run)
}

// settle does one round. Only one that failed sets a timer, for the repeat of
// its own calls: compareDelay grows it and gives it its jitter.
func (r Registrar) settle(run *removal) {
	over, failed := r.round(run)
	removals.mu.Lock()
	defer removals.mu.Unlock()
	run.busy = false
	switch {
	case over:
	case run.again:
		run.again = false
		r.ask(run)
	case failed:
		var pause *time.Timer
		pause = time.AfterFunc(compareDelay(run.try), func() {
			removals.mu.Lock()
			defer removals.mu.Unlock()
			if run.retry == pause { // else a request came first
				run.retry, run.busy = nil, true
				go r.settle(run)
			}
		})
		run.retry = pause
		run.try++
	}
}

// round tries what is left of run once.
func (r Registrar) round(run *removal) (over, failed bool) {
	removals.mu.Lock()
	n, finish, ended, asked, try := run.note, run.finish, run.ended, run.asked, run.try
	removals.mu.Unlock()

	client := OwnService()
	var rightErr, recordErr error
	if n.Right && client != nil {
		unlock := lockCaller(n.ID)
		rightErr = client.Remove(context.Background(), n.ID)
		unlock()
		if rightErr == nil {
			r.Log.Info("notification caller removed", "id", n.ID)
			if ended != nil {
				ended()
			}
		}
	}
	if finish != nil {
		recordErr = finish()
	}

	removals.mu.Lock()
	defer removals.mu.Unlock()
	if run.asked == asked {
		run.Right = run.Right && (client == nil || rightErr != nil)
		if finish != nil && recordErr == nil {
			run.Record, run.finish = false, nil
		}
	}
	var noteErr error
	if !run.noted {
		noteErr = r.writeNote(run.note)
		run.noted = noteErr == nil
	}
	if !run.Record && (!run.Right || client == nil) {
		if run.Right {
			r.Log.Warn("this Sovereign runs no notification service now; the removal of the caller is kept for the next start", "id", n.ID)
		} else {
			noteErr = r.removeNote(n.ID)
		}
		if noteErr == nil {
			delete(removals.run, r.notePath(n.ID))
			return true, false
		}
	}
	err := errors.Join(rightErr, recordErr, noteErr)
	switch {
	case err == nil:
	case try+1 >= registerTries:
		r.Log.Error("the removal of a child has still not ended; it is tried again. While right is true, DELETE /v1/callers/{id} of the notification service ends its right by hand",
			"id", n.ID, "tries", try+1, "right", run.Right, "record", run.Record, "err", err)
	default:
		r.Log.Warn("the removal of a child has not ended yet", "id", n.ID, "try", try+1, "right", run.Right, "record", run.Record, "err", err)
	}
	return false, err != nil
}

func (r Registrar) readNote(id string) (n note, err error) {
	if r.Records == "" {
		return n, fs.ErrNotExist
	}
	raw, err := os.ReadFile(r.notePath(id))
	if err == nil {
		err = json.Unmarshal(raw, &n)
	}
	if err == nil && n.ID != id {
		err = fmt.Errorf("the note names %q", n.ID)
	}
	return n, err
}

// writeNote returns once the note is on the volume.
func (r Registrar) writeNote(n note) error {
	if r.Records == "" {
		return nil
	}
	if n.ID == "" || n.ID != filepath.Base(n.ID) || strings.HasPrefix(n.ID, ".") {
		return fmt.Errorf("%q is no deployment id", n.ID)
	}
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	dir := filepath.Join(r.Records, removalsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+n.ID+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), r.notePath(n.ID)); err != nil {
		return err
	}
	folder, err := os.Open(dir) //nolint:gosec // the records' own folder: the name of the file is on the volume with it
	if err != nil {
		return err
	}
	return errors.Join(folder.Sync(), folder.Close())
}

func (r Registrar) removeNote(id string) error {
	if r.Records == "" {
		return nil
	}
	if err := os.Remove(r.notePath(id)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
