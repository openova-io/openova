package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wiperesume/lease"
)

// Two programs with a store each on one folder: the record belongs to the one
// that removes the installation, and after it an old copy is refused (SOV-738).
func TestStore_ARecordBelongsToTheProgramThatRemovesTheInstallation(t *testing.T) {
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
	one := open()
	if err := one.Save(Record{ID: id, Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	two := open()
	if err := two.Save(Record{ID: id, Status: "ready", Error: "saved by the other"}); err != nil {
		t.Fatalf("without a removal both programs save: %v", err)
	}

	hold, err := one.Wipes().Try(id)
	if err != nil {
		t.Fatal(err)
	}
	var held *lease.HeldError
	if err := two.Save(Record{ID: id, Status: "failed"}); !errors.As(err, &held) {
		t.Errorf("a save during the removal: %v", err)
	}
	if err := two.Delete(id); !errors.As(err, &held) {
		t.Errorf("a delete during the removal: %v", err)
	}
	if err := one.Save(Record{ID: id, Status: "wiping"}); err != nil {
		t.Errorf("the program that removes cannot save: %v", err)
	}
	if rec, err := two.Load(id); err != nil || rec.Status != "wiping" {
		t.Errorf("the record is %q, %v", rec.Status, err)
	}
	if err := one.Delete(id); err != nil {
		t.Errorf("the program that removes cannot delete: %v", err)
	}
	hold.End()

	if err := two.Save(Record{ID: id, Status: "ready"}); !errors.Is(err, lease.ErrMoved) {
		t.Errorf("a save of an old copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Errorf("the removed record is back: %v", err)
	}
	recs, err := open().LoadAll(func(path string, err error) { t.Errorf("%s: %v", path, err) })
	if err != nil || len(recs) != 0 {
		t.Errorf("a lease was read as a record: %v, %v", recs, err)
	}
	if (*Store)(nil).Wipes() != nil {
		t.Error("a nil store has leases")
	}
}
