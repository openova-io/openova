package store

import (
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestSaveRefusesAFullRecordOfAReleasedChild (SOV-430): once a Store saved or
// read a released record, it refuses any other record for that id, so a late
// save of the full record cannot bring the child's credential or state back,
// and a save through the released Deployment (an event the parent emits for
// it after a restart) cannot add to the tombstone; a new Store learns it from
// Load and LoadAll; Delete forgets it.
func TestSaveRefusesAFullRecordOfAReleasedChild(t *testing.T) {
	const id = "0123456789abcdef"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	serial := int64(3)
	tomb := Record{ID: id, Status: StatusReleased, Custody: Custody{ReleasedAt: &at, StateSerial: &serial}}
	full := Record{ID: id, Status: "ready", Request: RedactedRequest{SovereignFQDN: "c.omani.works"}}
	added := tomb
	added.Events = []provisioner.Event{{Time: "2026-12-02T00:00:00Z", Phase: "dns-delegation", Level: "error", Message: "the Organization pool domains omani.homes are not delegated"}}

	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(full); err != nil {
		t.Fatalf("a full record before the release: %v", err)
	}
	if err := s.Save(tomb); err != nil {
		t.Fatalf("the tombstone: %v", err)
	}
	for name, rec := range map[string]Record{"a full record": full, "the tombstone with an event": added} {
		err = s.Save(rec)
		if err == nil || !strings.Contains(err.Error(), "is released") {
			t.Fatalf("%s after the release: %v, want a refusal", name, err)
		}
	}
	if err := s.Save(tomb); err != nil {
		t.Fatalf("the tombstone again: %v", err)
	}
	if got, err := s.Load(id); err != nil || got.Status != StatusReleased || len(got.Events) != 0 {
		t.Fatalf("the record on disk after the refused saves: %v %+v", err, got)
	}

	for name, read := range map[string]func(*Store) error{
		"Load":    func(s *Store) error { _, err := s.Load(id); return err },
		"LoadAll": func(s *Store) error { _, err := s.LoadAll(nil); return err },
	} {
		fresh, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := read(fresh); err != nil {
			t.Fatal(err)
		}
		if err := fresh.Save(full); err == nil {
			t.Errorf("a Store that read the tombstone with %s saved a full record", name)
		}
		if err := fresh.Save(added); err == nil {
			t.Errorf("a Store that read the tombstone with %s saved an event over it", name)
		}
		if err := fresh.Save(tomb); err != nil {
			t.Errorf("a Store that read the tombstone with %s refused the tombstone itself: %v", name, err)
		}
	}

	if err := s.Delete(id); err != nil {
		t.Fatal(err)
	}
	// A second save of a record that is not released is not refused.
	for _, rec := range []Record{full, full, {ID: "fedcba9876543210", Status: "ready"}, {ID: "fedcba9876543210", Status: "ready"}} {
		if err := s.Save(rec); err != nil {
			t.Fatalf("%s with status %s, after Delete or of another deployment: %v", rec.ID, rec.Status, err)
		}
	}
}

// TestSaveFreesTheKeyOfATombstoneOnce (CTL-634): the one change of a released
// record a Store takes is the fingerprint of its cloud key taken off with the
// time written, also after a restart; nothing else beside it, not without the
// time, not a second time and never back.
func TestSaveFreesTheKeyOfATombstoneOnce(t *testing.T) {
	const id = "0123456789abcdef"
	at, later := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tomb := Record{ID: id, Status: StatusReleased, OwnerEmail: "owner@example.org", Custody: Custody{ReleasedAt: &at},
		Request: RedactedRequest{SovereignFQDN: "c.omani.works", CloudCredentialFingerprint: map[string]string{"aws": "f1"}}}
	freed := tomb
	freed.Request.CloudCredentialFingerprint, freed.Custody.CredentialFreedAt = nil, &at

	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(tomb); err != nil {
		t.Fatal(err)
	}
	refused := func(name string, rec Record) {
		t.Helper()
		if err := s.Save(rec); err == nil || !strings.Contains(err.Error(), "is released") {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
	noTime, keeps, more := freed, freed, freed
	noTime.Custody.CredentialFreedAt = nil
	keeps.Request.CloudCredentialFingerprint = tomb.Request.CloudCredentialFingerprint
	more.OwnerEmail = "other@example.org"
	refused("no fingerprint and no time", noTime)
	refused("a time beside the fingerprint", keeps)
	refused("another change beside it", more)

	if s, err = New(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadAll(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(freed); err != nil {
		t.Fatalf("the freed tombstone: %v", err)
	}
	if err := s.Save(freed); err != nil {
		t.Errorf("the freed tombstone again: %v", err)
	}
	again := freed
	again.Custody.CredentialFreedAt = &later
	refused("another time", again)
	refused("the fingerprint back", tomb)
	if got, err := s.Load(id); err != nil || len(got.Request.CloudCredentialFingerprint) != 0 || got.Custody.CredentialFreedAt == nil || !got.Custody.CredentialFreedAt.Equal(at) {
		t.Errorf("the record on disk: %+v %v", got, err)
	}
}
