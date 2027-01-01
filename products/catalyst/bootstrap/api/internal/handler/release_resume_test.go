package handler

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// restartRel is the parent after a stop: a new handler on the same volume, with
// the records read from disk.
func restartRel(t *testing.T, f *relFixture) (*Handler, *lifecycle.Custody) {
	t.Helper()
	st, err := store.New(f.st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t)
	h.log, h.store, h.jobs, h.kubeconfigsDir = f.h.log, st, f.h.jobs, f.h.kubeconfigsDir
	h.restoreFromStore()
	return h, &lifecycle.Custody{Store: Custody(h), Log: h.log}
}

// tombstoneOnly saves the tombstone of the child as the release does and stops
// there: nothing after that save runs.
func tombstoneOnly(t *testing.T, f *relFixture, mailService string, note []string) {
	t.Helper()
	f.dep.mu.Lock()
	rec := f.dep.toRecord()
	f.dep.mu.Unlock()
	rec.Custody.MailService, rec.Custody.ToRemove = mailService, note
	if err := f.st.Save(lifecycle.Tombstone(rec, time.Now(), 7, relLineage)); err != nil {
		t.Fatal(err)
	}
}

func noteOnDisk(t *testing.T, f *relFixture) []string {
	t.Helper()
	st, err := store.New(f.st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.Load(relID)
	if err != nil {
		t.Fatal(err)
	}
	if !lifecycle.IsTombstone(rec) {
		t.Fatalf("the record is no tombstone: %+v", rec)
	}
	return rec.Custody.ToRemove
}

func noteStruck(t *testing.T, f *relFixture) func() bool {
	return func() bool {
		note := noteOnDisk(t, f)
		return note != nil && len(note) == 0
	}
}

// TestTheStartFinishesAReleaseThatAStopCutOff: the parent stops between the
// saved tombstone and the start of the removal. Its next start removes what is
// left at every place and ends the right to send notices, once; the start after
// that has nothing to do. The files of another deployment stay.
func TestTheStartFinishesAReleaseThatAStopCutOff(t *testing.T) {
	both := []string{store.RemoveHolds, store.RemoveCaller}
	for _, c := range []struct {
		name, mailService string
		note              []string
		calls             string
	}{
		{"own mail service", "own", both, "DELETE /v1/callers/" + relID},
		{"mail service of the parent", "parent", []string{store.RemoveHolds}, ""},
		{"a tombstone without the note", "own", nil, "DELETE /v1/callers/" + relID},
		{"a tombstone without the note, parent's mail", "parent", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			withNotifySeams(t, nil)
			f := newRelFixture(t)
			tombstoneOnly(t, f, c.mailService, c.note)

			_, custody := restartRel(t, f)
			custody.Resume()
			waitForNotify(t, "nothing is left to remove", noteStruck(t, f))
			for _, path := range f.files {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("still held after the start: %s (%v)", path, err)
				}
			}
			for _, path := range f.other {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("a file of another deployment: %v", err)
				}
			}

			_, custody = restartRel(t, f)
			custody.Resume()
			time.Sleep(50 * time.Millisecond)
			if got := stub.calls(); got != c.calls {
				t.Errorf("calls %q, want %q", got, c.calls)
			}
		})
	}
}

// TestAReleaseNotesWhatItLeavesAndTheStartGoesOn: the notification service
// does not take the removal of the release. The note keeps the caller, the
// custody report names it, and the next start ends it.
func TestAReleaseNotesWhatItLeavesAndTheStartGoesOn(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusServiceUnavailable, ""))
	withNotifySeams(t, nil)
	// The parent stops in the pause after the first failure.
	notifycallers.RetryDelay = func(int) time.Duration { return time.Hour }
	f := newRelFixture(t)
	if got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID+"?mailService=own", f.send(t), releaseBody(7)); got.Code != http.StatusOK {
		t.Fatalf("release: status %d: %s", got.Code, got.Body)
	}
	waitForNotify(t, "the service refuses", func() bool { return strings.Contains(f.logs.String(), "the removal of a child has not ended yet") })
	if note := noteOnDisk(t, f); !slices.Equal(note, []string{store.RemoveCaller}) {
		t.Fatalf("the note after the release: %v", note)
	}
	if got := call(f.router(), http.MethodGet, "/api/v1/deployments/"+relID+"/custody", "", ""); !strings.Contains(got.Body.String(), `"toRemove":["notificationCaller"]`) {
		t.Errorf("the custody report does not name it: %d %s", got.Code, got.Body)
	}

	tries := len(stub.requests())
	stub = startNoticeStub(t, noticeAnswer(http.StatusNotFound, ""))
	h, custody := restartRel(t, f)
	custody.Resume()
	waitForNotify(t, "the caller is struck", noteStruck(t, f))
	if got := stub.calls(); tries == 0 || got != "DELETE /v1/callers/"+relID {
		t.Errorf("%d tries before the stop, after the start %q", tries, got)
	}
	waitForNotify(t, "the parent's memory follows the disk", func() bool {
		child, ok := Custody(h).Child(relID)
		return ok && child.Record.Custody.ToRemove != nil && len(child.Record.Custody.ToRemove) == 0
	})
}

// TestTheStrikeWaitsForTheRelease: the caller is gone while the release still
// scans the parent's places. The note is struck after the release, so its scan
// never finds the temporary file of that save.
func TestTheStrikeWaitsForTheRelease(t *testing.T) {
	startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	withNotifySeams(t, nil)
	f := newRelFixture(t)
	tombstoneOnly(t, f, "own", []string{store.RemoveCaller})
	h, _ := restartRel(t, f)
	unlock := lifecycle.LockRelease(relID)
	Custody(h).EndCaller(relID, "own")
	waitForNotify(t, "the caller is removed", func() bool { return strings.Contains(f.logs.String(), "notification caller removed") })
	time.Sleep(50 * time.Millisecond)
	early := noteOnDisk(t, f)
	unlock()
	if !slices.Equal(early, []string{store.RemoveCaller}) {
		t.Errorf("struck while the release still ran: %v", early)
	}
	waitForNotify(t, "the caller is struck", noteStruck(t, f))
}

// TestTheStartWritesNoRemovedRecordBack: the record goes while the removal of
// the caller is under way. The strike that follows does not write it again.
func TestTheStartWritesNoRemovedRecordBack(t *testing.T) {
	asked, goOn := make(chan struct{}), make(chan struct{})
	startNoticeStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		close(asked)
		<-goOn
		w.WriteHeader(http.StatusNoContent)
	})
	withNotifySeams(t, nil)
	f := newRelFixture(t)
	tombstoneOnly(t, f, "own", []string{store.RemoveCaller})
	h, custody := restartRel(t, f)
	custody.Resume()
	<-asked
	if err := h.store.Delete(relID); err != nil {
		t.Fatal(err)
	}
	close(goOn)
	waitForNotify(t, "the strike is refused", func() bool {
		return strings.Contains(f.logs.String(), "the note of the removed notification caller was not struck")
	})
	if _, err := os.Stat(filepath.Join(f.st.Dir(), relID+".json")); !os.IsNotExist(err) {
		t.Fatalf("the removed record is back: %v", err)
	}
}
