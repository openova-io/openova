package store

import (
	"errors"
	"os"
	"testing"
)

func TestSaveHeld_SavesOnlyWhileHeld(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held := true
	ask := func() bool { return held }
	rec := Record{ID: "a1", Status: "ready"}
	if err := s.SaveHeld(rec, ask); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load("a1"); err != nil || got.Status != "ready" {
		t.Fatalf("a held record: %+v, %v", got, err)
	}

	held = false
	if err := s.Delete("a1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveHeld(rec, ask); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("a save after the removal returned %v, want ErrNotHeld", err)
	}
	if _, err := s.Load("a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the removed record is on the disk again: %v", err)
	}
	if err := s.Save(rec); err != nil {
		t.Fatalf("a record that arrives under the same id must be saved: %v", err)
	}
}
