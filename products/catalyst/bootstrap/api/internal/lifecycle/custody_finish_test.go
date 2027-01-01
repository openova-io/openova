package lifecycle

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestResumeRemovesWhatAReleaseLeft: a place that could not be emptied keeps
// its entry in the note; the start that can empty it strikes the entry.
func TestResumeRemovesWhatAReleaseLeft(t *testing.T) {
	f := custNew(t)
	if code, _, raw := f.finalise(f.bearer(), custGood); code != http.StatusOK {
		t.Fatalf("the release: %d %s", code, raw)
	}
	note := func() []string {
		t.Helper()
		st, err := store.New(f.p.Records)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := st.Load(custID)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Custody.ToRemove
	}
	if got := note(); slices.Contains(got, store.RemoveHolds) || got == nil {
		t.Fatalf("the note after a clean release: %#v", got)
	}

	// The note as a stop leaves it, with files at every place.
	f.st.mu.Lock()
	f.st.rec.Custody.ToRemove = []string{store.RemoveHolds}
	tomb := f.st.rec
	f.st.mu.Unlock()
	if err := f.st.Release(custID, tomb); err != nil {
		t.Fatal(err)
	}
	f.plant(custID)

	f.c.remove = func(string) error { return errors.New("permission denied") }
	f.c.Resume()
	if got := note(); !slices.Equal(got, []string{store.RemoveHolds}) {
		t.Fatalf("the note after a start that removed nothing: %v", got)
	}
	f.c.remove = nil
	f.c.Resume()
	if got := note(); got == nil || len(got) != 0 {
		t.Fatalf("the note after the start that removed it: %#v", got)
	}
	if left := f.left(custID); len(left) != 0 {
		t.Fatalf("still held: %v", left)
	}
}

// TestResumeLeavesAChildThatIsNotReleased: a held child loses nothing.
func TestResumeLeavesAChildThatIsNotReleased(t *testing.T) {
	f := custNew(t)
	before := f.left(custID)
	f.c.Resume()
	if after := f.left(custID); len(before) == 0 || !slices.Equal(before, after) {
		t.Fatalf("held before %v, after %v", before, after)
	}
	if len(f.st.callersEnded) != 0 {
		t.Fatalf("callers ended: %v", f.st.callersEnded)
	}
}
