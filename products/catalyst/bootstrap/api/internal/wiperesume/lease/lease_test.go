package lease

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testTTL leaves a holder three seconds for a renewal, also on a busy machine.
const testTTL = 4 * time.Second

func program(dir string) *Leases {
	l := New(dir)
	l.ttl = testTTL
	return l
}

// die ends the program of h as a killed process ends: nothing is given back.
func die(h *Hold) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.over = true
	h.beat.Stop()
	h.expiry.Stop()
}

func take(t *testing.T, l *Leases, id string) *Hold {
	t.Helper()
	h, err := l.Try(id)
	if err != nil {
		t.Fatalf("the lease was refused: %v", err)
	}
	return h
}

func refused(t *testing.T, l *Leases, id, holder string) {
	t.Helper()
	var held *HeldError
	if _, err := l.Try(id); !errors.As(err, &held) || held.Holder != holder {
		t.Fatalf("got %v, want the lease held by %s", err, holder)
	}
}

func save(l *Leases, id string) (wrote bool, err error) {
	err = l.Write(id, func() error { wrote = true; return nil })
	return wrote, err
}

func TestTry_ExactlyOneOfManyPrograms(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var got atomic.Int32
	var all sync.WaitGroup
	for range 12 {
		all.Go(func() {
			if h, err := program(dir).Try("dep"); err == nil {
				got.Add(1)
				t.Cleanup(h.End)
			}
		})
	}
	all.Wait()
	if got.Load() != 1 {
		t.Fatalf("%d programs hold the lease at once, want 1", got.Load())
	}
}

func TestTry_AHolderThatRenewsKeepsItAndAnEndFreesItAtOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := program(dir), program(dir)
	h := take(t, a, "dep")
	refused(t, a, "dep", a.me) // the same program asks a second time
	refused(t, b, "dep", a.me)
	time.Sleep(2 * testTTL)
	refused(t, b, "dep", a.me)
	if err := h.Check(); err != nil {
		t.Fatalf("a renewed lease is lost: %v", err)
	}
	h.End()
	h.End()
	next := take(t, b, "dep")
	defer next.End()
	if next.token != h.token+1 {
		t.Errorf("token %d after %d", next.token, h.token)
	}
}

func TestFollow_TakesOverOnlyAfterTheLeaseRanOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := program(dir)
	dead := take(t, a, "dep")
	die(dead)
	b := program(dir)
	b.Look("dep")
	began := time.Now()
	reasons, got := make(chan string, 9), make(chan *Hold, 1)
	b.Follow("dep", func(why string) { reasons <- why }, func(h *Hold, waited string) {
		reasons <- waited
		got <- h
	})
	h := <-got
	defer h.End()
	if waited := time.Since(began); waited < testTTL*9/10 {
		t.Errorf("taken over after %v, before the lease of %v ran out", waited, testTTL)
	}
	want := (&HeldError{Holder: a.me}).Error()
	if len(reasons) != 2 || <-reasons != want || <-reasons != want {
		t.Errorf("the reason was not said once and handed on")
	}
	if h.token != dead.token+1 || h.Moved() {
		t.Errorf("token %d after %d, moved %v; want one more, and a record nobody changed", h.token, dead.token, h.Moved())
	}
}

// Two programs of which the first stands still past its lease, as a frozen one does.
func TestHold_ALateHolderChecksWritesAndEndsNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := program(dir), program(dir)
	late := take(t, a, "dep")
	ctx, cancel := late.Context(context.Background())
	defer cancel()
	die(late) // no beat; its own clock is put forward so that only the file tells
	late.mu.Lock()
	late.over, late.until = false, time.Now().Add(time.Hour)
	late.mu.Unlock()
	b.Look("dep")
	time.Sleep(testTTL)
	h := take(t, b, "dep")
	defer h.End()

	if err := Check(ctx); !errors.Is(err, ErrLost) {
		t.Errorf("the late holder's next step was answered %v", err)
	}
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrLost) {
			t.Errorf("the work ended with %v", context.Cause(ctx))
		}
	case <-time.After(10 * time.Second):
		t.Error("the late holder's work goes on")
	}
	if wrote, err := save(a, "dep"); wrote || err == nil {
		t.Errorf("the late holder wrote the record: %v, %v", wrote, err)
	}
	late.End()
	if wrote, err := save(a, "dep"); wrote || err == nil {
		t.Errorf("the late holder wrote the record after its end: %v, %v", wrote, err)
	}
	if wrote, err := save(b, "dep"); !wrote || err != nil {
		t.Errorf("the holder could not write: %v, %v", wrote, err)
	}
	if err := h.Check(); err != nil {
		t.Errorf("the late holder's end took the lease from its successor: %v", err)
	}
}

// The holder gives up before anybody else may begin, also when only its renewal fails.
func TestHold_EndsByItselfBeforeTheLeaseRunsOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := program(dir)
	h := take(t, a, "dep")
	defer h.End()
	began := time.Now()
	ctx, cancel := h.Context(context.Background())
	defer cancel()
	if err := os.Rename(filepath.Join(dir, folder), filepath.Join(dir, "away")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, folder), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.Check(); err == nil {
		t.Error("a lease that cannot be read allows the next step")
	}
	<-ctx.Done()
	if after := time.Since(began); after >= testTTL {
		t.Errorf("the work ended after %v, past the lease of %v", after, testTTL)
	}
}

func TestWrite_RefusesAnOldCopyUntilTheRecordIsReadAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := program(dir), program(dir)
	a.Look("dep")
	if wrote, err := save(a, "dep"); !wrote || err != nil {
		t.Fatalf("a record without a lease was not saved: %v", err)
	}
	b.Look("dep")
	h := take(t, b, "dep")
	if wrote, err := save(a, "dep"); wrote || err == nil {
		t.Errorf("saved during another program's lease: %v, %v", wrote, err)
	}
	h.End()
	if wrote, err := save(a, "dep"); wrote || !errors.Is(err, ErrMoved) {
		t.Errorf("an old copy was saved after another program's lease: %v, %v", wrote, err)
	}
	again := take(t, a, "dep")
	if !again.Moved() {
		t.Fatal("the change by the other program was not seen")
	}
	if wrote, err := save(a, "dep"); wrote || !errors.Is(err, ErrMoved) {
		t.Errorf("an old copy was saved under a new lease: %v, %v", wrote, err)
	}
	again.End() // without having read the record
	if wrote, _ := save(a, "dep"); wrote {
		t.Error("an old copy was saved because its program had held the lease")
	}
	again = take(t, a, "dep")
	again.Reread()
	if wrote, err := save(a, "dep"); !wrote || err != nil {
		t.Errorf("a record read again was not saved: %v", err)
	}
	again.End()
	if wrote, err := save(a, "dep"); !wrote || err != nil {
		t.Errorf("not saved after its own lease: %v", err)
	}
}

// A holder that writes the record and then ends without a renewal has changed the
// lease too, so the next program knows that its copy is old.
func TestWrite_OfTheHolderMovesTheLease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := program(dir), program(dir)
	h := take(t, a, "dep")
	b.Look("dep")
	if _, err := save(a, "dep"); err != nil {
		t.Fatal(err)
	}
	die(h)
	b.Look("dep")
	time.Sleep(testTTL)
	next := take(t, b, "dep")
	defer next.End()
	if !next.Moved() {
		t.Error("the record changed after the look and nobody says so")
	}
}

func TestNilLeases_AProgramWithoutAStoreIsAlone(t *testing.T) {
	t.Parallel()
	var l *Leases
	h, err := l.Try("dep")
	if err != nil || h.Check() != nil || h.Moved() {
		t.Fatalf("got %v", err)
	}
	ctx, cancel := h.Context(context.Background())
	defer cancel()
	if err := Check(ctx); err != nil {
		t.Errorf("got %v", err)
	}
	if wrote, err := save(l, "dep"); !wrote || err != nil {
		t.Errorf("not saved: %v", err)
	}
	h.End()
}

func TestLeases_AnIdNeverLeavesTheFolder(t *testing.T) {
	t.Parallel()
	l := program(t.TempDir())
	for _, id := range []string{"", ".", "..", "../dep", "a/b"} {
		if _, err := l.Try(id); err == nil {
			t.Errorf("a lease was taken for %q", id)
		}
	}
}
