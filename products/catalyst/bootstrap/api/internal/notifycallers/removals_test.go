package notifycallers

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// removalFixture is a registrar whose service answers with status, and the count of its calls.
func removalFixture(t *testing.T, status *atomic.Int32) (Registrar, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(service.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("caller"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{EnvURL: service.URL, EnvTokenFile: token}
	prevOwn, prevDelay := OwnService, RetryDelay
	OwnService = func() *Client { return FromEnv(func(name string) string { return env[name] }) }
	RetryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { until(t, "idle", Idle); OwnService, RetryDelay = prevOwn, prevDelay })
	return Registrar{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Records: t.TempDir()}, &calls
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

func exists(r Registrar, id string) bool {
	_, err := os.Stat(r.notePath(id))
	return err == nil
}

// TestARemovalOutlastsAnOutage: it has no last try, and its note stays until the service has taken it.
func TestARemovalOutlastsAnOutage(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	r, calls := removalFixture(t, &status)
	r.Remove("child")
	until(t, "more tries than a short outage needs", func() bool { return calls.Load() > 20 })
	if !exists(r, "child") || !r.Removing("child") {
		t.Error("the removal is forgotten before the service took it")
	}
	status.Store(http.StatusNoContent)
	until(t, "the end", Idle)
	if exists(r, "child") || r.Removing("child") {
		t.Error("the note outlives the removal")
	}
}

// TestTheRightWaitsForNoFile: the right goes at once, however long the files take, and is asked for once.
func TestTheRightWaitsForNoFile(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	r, calls := removalFixture(t, &status)
	if err := r.Begin("child"); err != nil {
		t.Fatal(err)
	}
	until(t, "the right is gone", func() bool { return calls.Load() == 1 })
	var tries atomic.Int32
	r.End("child", func() error {
		if tries.Add(1) < 5 {
			return errors.New("a file is left")
		}
		return nil
	})
	until(t, "the end", Idle)
	if tries.Load() != 5 || calls.Load() != 1 || exists(r, "child") {
		t.Errorf("%d tries of the files, %d calls, note %t", tries.Load(), calls.Load(), exists(r, "child"))
	}
}

// TestAWipeKeepsTheRecord: a wipe asked while a removal of the record goes on needs the record, so that removal ends.
func TestAWipeKeepsTheRecord(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	r, _ := removalFixture(t, &status)
	if err := r.Begin("child"); err != nil {
		t.Fatal(err)
	}
	if !r.RemovingRecord("child") {
		t.Error("the removal of the record is not known")
	}
	var wiped, late atomic.Bool
	r.End("child", func() error {
		if wiped.Load() {
			late.Store(true)
		}
		return errors.New("a file is left")
	})
	r.Remove("child")
	if r.RemovingRecord("child") {
		t.Error("the wipe did not take the record over")
	}
	until(t, "the end", Idle)
	wiped.Store(true)
	time.Sleep(20 * time.Millisecond)
	if late.Load() || exists(r, "child") {
		t.Errorf("the record is still being removed (%t), note %t", late.Load(), exists(r, "child"))
	}
}

// TestARightIsKeptInMindWithoutAService: a start without the address of the service does not drop the removal.
func TestARightIsKeptInMindWithoutAService(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	r, calls := removalFixture(t, &status)
	if err := r.writeNote(note{ID: "child", Right: true}); err != nil {
		t.Fatal(err)
	}
	service := OwnService
	OwnService = func() *Client { return nil }
	r.Resume()
	until(t, "idle", Idle)
	if !r.Removing("child") {
		t.Fatal("the removal is dropped")
	}
	OwnService = service
	r.Resume()
	until(t, "the end", Idle)
	if calls.Load() != 1 || r.Removing("child") {
		t.Errorf("%d calls, removing %t", calls.Load(), r.Removing("child"))
	}
}

// TestBeginFailsWithoutItsNote: nothing may be removed then.
func TestBeginFailsWithoutItsNote(t *testing.T) {
	var status atomic.Int32
	r, calls := removalFixture(t, &status)
	if err := os.WriteFile(filepath.Join(r.Records, removalsDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"child", "", "../child", ".child"} {
		if err := r.Begin(id); err == nil {
			t.Errorf("%q is taken as noted", id)
		}
	}
	if !Idle() || calls.Load() != 0 {
		t.Errorf("a removal runs, %d calls", calls.Load())
	}
}
