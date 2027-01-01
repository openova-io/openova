package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Two programs with a store each on one folder: once one of them removes the
// installation, an old copy of the record at the other one is refused (SOV-738).
func TestStore_AnOldCopyIsNotWrittenOverARemoval(t *testing.T) {
	const id = "dep-1"
	dir := t.TempDir()
	open := func() *Store {
		s, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadAll(nil); err != nil {
			t.Fatal(err)
		}
		return s
	}
	yes := func() bool { return true }
	one := open()
	if err := one.Save(Record{ID: id, Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	two := open()
	if one.Moved(id) || two.Moved(id) {
		t.Error("a record that nobody wrote since counts as moved")
	}
	if err := two.SaveHeld(Record{ID: id, Status: "ready", Error: "saved by the other"}, yes); err != nil {
		t.Fatalf("without a removal both programs save: %v", err)
	}
	if !one.Moved(id) {
		t.Error("the save of the other program is not seen")
	}

	if err := one.SaveHeld(Record{ID: id, Status: "wiping"}, yes); err != nil {
		t.Errorf("the program that removes cannot save: %v", err)
	}
	if err := two.SaveHeld(Record{ID: id, Status: "failed"}, yes); !errors.Is(err, ErrEnded) {
		t.Errorf("a save during the removal: %v", err)
	}
	if rec, err := two.Load(id); err != nil || rec.Status != "wiping" || !two.Moved(id) {
		t.Errorf("the record is %q, %v; a Load alone must not make the old copy a new one", rec.Status, err)
	}
	if rec, err := two.Again(id); err != nil || rec.Status != "wiping" || two.Moved(id) {
		t.Errorf("read again: %q, %v, moved %v", rec.Status, err, two.Moved(id))
	}
	if err := one.Delete(id); err != nil {
		t.Fatal(err)
	}
	if !two.Moved(id) {
		t.Error("the removal of the record is not seen")
	}
	if err := two.SaveHeld(Record{ID: id, Status: "wiping"}, yes); !errors.Is(err, ErrEnded) {
		t.Errorf("a save of an old copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Errorf("the removed record is back: %v", err)
	}
}
