package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
)

// What Custody.ToRemove names.
const (
	// RemoveHolds is what the parent holds of the child in its own places: the
	// files, the cluster clients and the loops that a release purges.
	RemoveHolds = "holds"
	// RemoveCaller is the child's right to send notices through the parent.
	RemoveCaller = "notificationCaller"
)

// MailServiceOwn is Custody.MailService of a child with a mail service of its
// own: only that child loses its right to send through the parent.
const MailServiceOwn = "own"

// Owed is what is still to be removed of a released child: ToRemove, or for a
// tombstone without that note everything a release removes.
func (c Custody) Owed() []string {
	if c.ToRemove != nil {
		return slices.Clone(c.ToRemove)
	}
	if c.MailService == MailServiceOwn {
		return []string{RemoveHolds, RemoveCaller}
	}
	return []string{RemoveHolds}
}

// Strike takes done off the note of the released child id, on disk, and
// returns the tombstone as it is then. It changes nothing else and works on
// the record that is there: one that was removed is ErrNotHeld and is not
// written again, and a note that no longer names done is not written either.
func (s *Store) Strike(id, done string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.path(id)
	if err != nil {
		return Record{}, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, ErrNotHeld
	}
	if err != nil {
		return Record{}, err
	}
	var before Record
	if err := json.Unmarshal(raw, &before); err != nil {
		return Record{}, fmt.Errorf("store: decode %q: %w", path, err)
	}
	if before.Status != StatusReleased {
		return Record{}, fmt.Errorf("store: deployment %q is %q, not released: it has no note of what is to be removed", id, before.Status)
	}
	after, owed := before, before.Custody.Owed()
	after.Custody.ToRemove = slices.DeleteFunc(slices.Clone(owed), func(n string) bool { return n == done })
	if before.Custody.ToRemove != nil && len(after.Custody.ToRemove) == len(owed) {
		return before, nil
	}
	// save refuses any record but the tombstone it knows: here that one changes.
	delete(s.released, id)
	if err := s.save(after); err != nil {
		s.noteReleased(before)
		return Record{}, err
	}
	return after, nil
}
