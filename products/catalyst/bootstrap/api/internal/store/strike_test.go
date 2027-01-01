package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func struckTomb(id string, note []string) Record {
	at, serial := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), int64(3)
	return Record{ID: id, Status: StatusReleased, Custody: Custody{ReleasedAt: &at, StateSerial: &serial, MailService: MailServiceOwn, ToRemove: note}}
}

// TestStrikeTakesOneEntryOffTheNote: an entry is struck on disk, the others
// stay, a finished note stays apart from a tombstone without one, and the Store
// then knows the struck tombstone as the released one.
func TestStrikeTakesOneEntryOffTheNote(t *testing.T) {
	const id = "0123456789abcdef"
	for name, note := range map[string][]string{"with a note": {RemoveHolds, RemoveCaller}, "written without the note": nil} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			tomb := struckTomb(id, note)
			if err := s.Save(tomb); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				done string
				left []string
			}{
				{RemoveHolds, []string{RemoveCaller}},
				{RemoveHolds, []string{RemoveCaller}},
				{RemoveCaller, []string{}},
				{RemoveCaller, []string{}},
			} {
				rec, err := s.Strike(id, step.done)
				if err != nil || rec.Custody.ToRemove == nil || !slices.Equal(rec.Custody.Owed(), step.left) {
					t.Fatalf("strike %s: %v, note %#v, want %v", step.done, err, rec.Custody.ToRemove, step.left)
				}
				fresh, err := New(dir)
				if err != nil {
					t.Fatal(err)
				}
				disk, err := fresh.Load(id)
				if err != nil || disk.Custody.ToRemove == nil || !slices.Equal(disk.Custody.ToRemove, step.left) {
					t.Fatalf("on disk after %s: %v, note %#v, want %v", step.done, err, disk.Custody.ToRemove, step.left)
				}
				if err := s.Save(rec); err != nil {
					t.Fatalf("the struck tombstone again: %v", err)
				}
			}
			if err := s.Save(Record{ID: id, Status: "ready"}); err == nil || !strings.Contains(err.Error(), "is released") {
				t.Fatalf("a full record after the strikes: %v, want a refusal", err)
			}
			if err := s.Save(tomb); err == nil {
				t.Fatal("an older note was saved over the struck one")
			}
		})
	}
}

// TestStrikeWritesNoRecordThatIsNotReleased: a removed record stays removed,
// and a record that is not released is left as it is.
func TestStrikeWritesNoRecordThatIsNotReleased(t *testing.T) {
	const gone, ready = "0123456789abcdef", "fedcba9876543210"
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(struckTomb(gone, []string{RemoveCaller})); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Strike(gone, RemoveCaller); !errors.Is(err, ErrNotHeld) {
		t.Errorf("a removed record: %v, want ErrNotHeld", err)
	}
	if _, err := os.Stat(filepath.Join(dir, gone+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed record is back: %v", err)
	}
	if err := s.Save(Record{ID: ready, Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Strike(ready, RemoveHolds); err == nil {
		t.Error("a record that is not released was struck")
	}
	if rec, err := s.Load(ready); err != nil || rec.Custody.ToRemove != nil {
		t.Errorf("the record that is not released: %v %+v", err, rec.Custody)
	}
}
