package notifycallers

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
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

// TestAFailedRemovalWaitsWithoutRunning: in the pause after a failure nothing
// runs for the child, however many children wait, and none holds another back.
func TestAFailedRemovalWaitsWithoutRunning(t *testing.T) {
	var status atomic.Int32
	r, _ := removalFixture(t, &status)
	OwnService = func() *Client { return nil }
	RetryDelay = func(int) time.Duration { return time.Hour }
	const children = 200
	before := runtime.NumGoroutine()
	tried := make([]atomic.Bool, children)
	for i := range children {
		id := "child" + strconv.Itoa(i)
		if err := r.Begin(id); err != nil {
			t.Fatal(err)
		}
		r.End(id, func() error { tried[i].Store(true); return errors.New("a file is left") })
	}
	for i := range tried {
		until(t, "each child is tried", tried[i].Load)
	}
	until(t, "nothing runs in the pauses", func() bool { return runtime.NumGoroutine() < before+children/10 })
	if !exists(r, "child0") || !r.Removing("child199") {
		t.Error("a removal is forgotten in its pause")
	}
	for i := range children {
		r.End("child"+strconv.Itoa(i), nil)
	}
	until(t, "the end", Idle)
}

// TestARequestEndsThePause: a new request is served at once, the pause it
// ended brings no round of its own, and the next failure pauses from the start.
func TestARequestEndsThePause(t *testing.T) {
	var status, pauses atomic.Int32
	var longest atomic.Int64
	status.Store(http.StatusServiceUnavailable)
	r, calls := removalFixture(t, &status)
	RetryDelay = func(try int) time.Duration {
		if int64(try) > longest.Load() {
			longest.Store(int64(try))
		}
		pauses.Add(1)
		return time.Hour
	}
	for n := range int32(3) {
		r.Remove("child")
		until(t, "the request is served", func() bool { return calls.Load() == n+1 })
		until(t, "the pause", func() bool { return pauses.Load() == n+1 })
	}
	status.Store(http.StatusNoContent)
	r.Remove("child")
	until(t, "the end", Idle)
	if calls.Load() != 4 || longest.Load() != 0 || exists(r, "child") {
		t.Errorf("%d calls, pause of try %d, note %t; want 4, 0, false", calls.Load(), longest.Load(), exists(r, "child"))
	}
}

// TestARequestDuringARoundIsNotLost: the round that runs has not seen it, so another follows without a pause.
func TestARequestDuringARoundIsNotLost(t *testing.T) {
	var status atomic.Int32
	r, _ := removalFixture(t, &status)
	OwnService = func() *Client { return nil }
	RetryDelay = func(int) time.Duration { return time.Hour }
	if err := r.Begin("child"); err != nil {
		t.Fatal(err)
	}
	r.End("child", func() error {
		r.End("child", func() error { return nil })
		return errors.New("a file is left")
	})
	until(t, "the end", Idle)
	if exists(r, "child") {
		t.Error("the note outlives the removal")
	}
}

// TestTheEndIsToldOnceTheServiceHasConfirmedIt: a released child strikes its caller off its note then,
// not while the service refuses, and a later request without a callback does not lose it.
func TestTheEndIsToldOnceTheServiceHasConfirmedIt(t *testing.T) {
	var status, told atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	r, calls := removalFixture(t, &status)
	r.Released("child", lifecycle.MailServiceOwn, func() {
		if !r.Removing("child") {
			t.Error("the note is gone before the end is told: a stop in between loses it")
		}
		told.Add(1)
	})
	until(t, "the service refused", func() bool { return calls.Load() > 5 })
	r.Remove("child")
	if told.Load() != 0 {
		t.Error("the end is told while the service still holds the caller")
	}
	status.Store(http.StatusNoContent)
	until(t, "the end", Idle)
	if told.Load() != 1 {
		t.Errorf("the end is told %d times, want 1", told.Load())
	}
}
